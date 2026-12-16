package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/canopy-network/canopy/cmd/rpc"
	"github.com/canopy-network/canopy/controller"
	"github.com/canopy-network/canopy/fsm"
	"github.com/canopy-network/canopy/lib"
	"github.com/canopy-network/canopy/lib/crypto"
	"github.com/canopy-network/canopy/store"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

var rootCmd = &cobra.Command{
	Use:   "canopy",
	Short: "the canopy blockchain software",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		config, validatorKey = InitializeDataDirectory(DataDir, lib.NewDefaultLogger())
		l = lib.NewLogger(lib.LoggerConfig{
			Level:      config.GetLogLevel(),
			Structured: config.Structured,
			JSON:       config.JSON,
		}, config.DataDirPath)
		if rpcURLFlag != "" {
			config.RPCUrl = rpcURLFlag
		}
		if adminURLFlag != "" {
			config.AdminRPCUrl = adminURLFlag
		}
		client = rpc.NewClient(config.RPCUrl, config.AdminRPCUrl)
		return nil
	},
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version number",
	// version is self-contained: skip data-dir initialization so it never
	// creates files or prompts for a password (e.g. when run non-interactively)
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		return nil
	},
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(lib.SoftwareVersion)
	},
}

var newValidatorKeyCmd = &cobra.Command{
	Use:   "new-validator-key",
	Short: "Generate a new validator key (replaces current one if exists)",
	// prevents the canopy root command to run and initialize directories
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		return nil
	},
	Run: func(cmd *cobra.Command, args []string) {
		privateValKeyPath := filepath.Join(DataDir, lib.ValKeyPath)
		if _, err := os.Stat(privateValKeyPath); err == nil {
			if !confirm("Are you sure you want to replace the existing validator key?") {
				log.Fatal("Aborting key replacement")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Fatalf("validator_key.json stat: %s", err.Error())
		}
		if err := WriteValidatorKeyToFile(DataDir, lib.NewDefaultLogger()); err != nil {
			log.Fatalf("writing validator key: %s", err.Error())
		}
	},
}

var (
	client, config, l                             = &rpc.Client{}, lib.Config{}, lib.LoggerI(nil)
	DataDir, validatorKey                         = "", crypto.PrivateKeyI(nil)
	rpcURLFlag, adminURLFlag, externalAddressFlag string
)

// globalFlag describes a persistent flag shared by the CLI and the auto-updater.
type globalFlag struct {
	name    string  // flag name, without the leading "--"
	value   *string // bound package-level variable
	def     string  // default value
	usage   string  // help text
	forward bool    // always forward to the child process, even when empty
}

// globalFlags is the single source of truth for the global persistent flags. It
// is consumed by registerPersistentFlags (to define them) and by GlobalFlagArgs
// (to forward them to a child canopy process).
var globalFlags = []globalFlag{
	{name: "data-dir", value: &DataDir, def: lib.DefaultDataDirPath(), usage: "custom data directory location", forward: true},
	{name: "rpc-url", value: &rpcURLFlag, usage: "override the RPC URL from config"},
	{name: "admin-url", value: &adminURLFlag, usage: "override the admin RPC URL from config"},
	{name: "external-address", value: &externalAddressFlag, usage: "P2P external address"},
}

func init() {
	rootCmd.AddCommand(startCmd)
	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(queryCmd)
	rootCmd.AddCommand(adminCmd)
	rootCmd.AddCommand(autoCompleteCmd)
	rootCmd.AddCommand(newValidatorKeyCmd)
	autoCompleteCmd.AddCommand(generateCompleteCmd)
	autoCompleteCmd.AddCommand(autoCompleteInstallCmd)
	registerPersistentFlags(rootCmd.PersistentFlags())
}

// registerPersistentFlags binds the global persistent flags onto the given flag
// set, shared by the CLI and the standalone auto-updater.
func registerPersistentFlags(fs *pflag.FlagSet) {
	for _, f := range globalFlags {
		fs.StringVar(f.value, f.name, f.def, f.usage)
	}
}

// ParseGlobalFlags parses the global flags from args, populates the package-level
// flag values, and returns the remaining positional arguments. It lets consumers
// outside of cobra (e.g. the auto-updater) honor them.
func ParseGlobalFlags(args []string) ([]string, error) {
	fs := pflag.NewFlagSet("canopy", pflag.ContinueOnError)
	fs.ParseErrorsAllowlist.UnknownFlags = true
	registerPersistentFlags(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return fs.Args(), nil
}

// GlobalFlagArgs reconstructs the global flags as arguments to forward to a child
// canopy process. Flags marked 'forward' are always emitted; the rest only when set.
func GlobalFlagArgs() []string {
	var args []string
	for _, f := range globalFlags {
		if f.forward || *f.value != "" {
			args = append(args, "--"+f.name, *f.value)
		}
	}
	return args
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "start the blockchain software",
	Run: func(cmd *cobra.Command, args []string) {
		Start()
	},
}

// Start() is the entrypoint of the application
func Start() {
	// start the validator TCP proxy (if configured)
	proxy := lib.NewValidatorTCPProxy(config.ValidatorTCPProxy, l)
	if err := proxy.Start(); err != nil {
		l.Fatal(err.Error())
	}
	var nextKey crypto.PrivateKeyI
	if _, legacy := validatorKey.(*crypto.BLS12381PrivateKey); legacy {
		key, err := crypto.LoadOrCreateQuantumValidatorKey(filepath.Join(config.DataDirPath, lib.QuantumValKeyPath))
		if err != nil {
			l.Fatal(err.Error())
		}
		if os.Getenv("CANOPY_ACTIVE_OPERATOR") == key.PublicKey().Address().String() {
			validatorKey = key
		} else {
			nextKey = key
		}
	}
	// initialize and start the metrics server
	metrics := lib.NewMetricsServer(validatorKey.PublicKey().Address(), float64(config.ChainId), lib.SoftwareVersion, config.MetricsConfig, l)
	// create a new database object from the config
	db, err := store.New(config, metrics, l)
	if err != nil {
		l.Fatal(err.Error())
	}
	// log the validator identity
	l.Infof("Using identity: Address: %s | PublicKey: %s",
		validatorKey.PublicKey().Address().String(), validatorKey.PublicKey().String())
	// initialize the state machine
	sm, err := fsm.New(config, db, nil, metrics, l)
	if err != nil {
		l.Fatal(err.Error())
	}
	// create a new instance of the application
	app, err := controller.New(sm, config, validatorKey, metrics, l)
	if err != nil {
		l.Fatal(err.Error())
	}
	var rotated chan struct{}
	if nextKey != nil {
		rotated = make(chan struct{}, 1)
		currentPub, nextPub := validatorKey.PublicKey().Bytes(), nextKey.PublicKey().Bytes()
		app.OnActiveCommittee = func(set *lib.ConsensusValidators) {
			if set.GetIndividualSignatures() && set.IndexOf(currentPub) < 0 && set.IndexOf(nextPub) >= 0 {
				select {
				case rotated <- struct{}{}:
				default:
				}
			}
		}
	}
	// initialize the rpc server
	rpcServer := rpc.NewServer(app, config, l)
	// start the metrics server
	metrics.Start()
	// start the application
	app.Start()
	// start the rpc server
	rpcServer.Start()
	// block until a kill signal is received
	rotate := waitForKill(rotated)
	proxy.Stop()
	// gracefully stop the app
	app.Stop()
	// gracefully stop the metrics server
	metrics.Stop()
	if rotate {
		l.Info("Restarting with the quantum validator identity from the active committee")
		binary, err := os.Executable()
		if err != nil {
			l.Fatal(err.Error())
		}
		if err = os.Setenv("CANOPY_ACTIVE_OPERATOR", nextKey.PublicKey().Address().String()); err != nil {
			l.Fatal(err.Error())
		}
		if err = syscall.Exec(binary, os.Args, os.Environ()); err != nil {
			l.Fatal(err.Error())
		}
	}
	// exit
	os.Exit(0)
}

// waitForKill() blocks until a kill signal is received
func waitForKill(rotated <-chan struct{}) bool {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGABRT)
	// block until kill signal is received
	defer signal.Stop(stop)
	select {
	case s := <-stop:
		l.Infof("Exit command %s received", s)
		return false
	case <-rotated:
		return true
	}
}

func getFirstPassword(log lib.LoggerI) string {
	// allow flag config to skip initial password (and its confirmation)
	if pwd != "" {
		return pwd
	}
	for {
		// get the password from the user
		log.Infof("Enter password for your new private key:")
		password, e := term.ReadPassword(int(os.Stdin.Fd()))
		if e != nil {
			log.Fatal(e.Error())
		}
		if len(password) == 0 {
			log.Infof("Password cannot be empty")
			continue
		}
		// confirm the password to protect against typos locking the user out of a new key
		log.Infof("Confirm password for your new private key:")
		confirm, e := term.ReadPassword(int(os.Stdin.Fd()))
		if e != nil {
			log.Fatal(e.Error())
		}
		if string(password) != string(confirm) {
			log.Infof("Passwords do not match, please try again")
			continue
		}
		return string(password)
	}
}

// InitializeDataDirectory() populates the data directory with configuration and data files if missing
func InitializeDataDirectory(dataDirPath string, log lib.LoggerI) (c lib.Config, privateValKey crypto.PrivateKeyI) {
	// make the data dir if missing
	if err := os.MkdirAll(dataDirPath, os.ModePerm); err != nil {
		log.Fatal(err.Error())
	}
	// make the config.json file if missing
	configFilePath := filepath.Join(dataDirPath, lib.ConfigFilePath)
	if _, err := os.Stat(configFilePath); errors.Is(err, os.ErrNotExist) {
		log.Infof("Creating %s file", lib.ConfigFilePath)
		if err = lib.DefaultConfig().WriteToFile(configFilePath); err != nil {
			log.Fatal(err.Error())
		}
	}
	// make the private key file if missing
	privateValKeyPath := filepath.Join(dataDirPath, lib.ValKeyPath)
	if _, err := os.Stat(privateValKeyPath); errors.Is(err, os.ErrNotExist) {
		if err := WriteValidatorKeyToFile(dataDirPath, log); err != nil {
			log.Fatal(err.Error())
		}
	}
	// make the proposals.json file if missing
	if _, err := os.Stat(filepath.Join(dataDirPath, lib.ProposalsFilePath)); errors.Is(err, os.ErrNotExist) {
		log.Infof("Creating %s file", lib.ProposalsFilePath)
		// create an example proposal
		blsPrivateKey, _ := crypto.NewBLS12381PrivateKey()
		proposals := make(fsm.GovProposals)
		a, _ := lib.NewAny(&lib.StringWrapper{Value: "example"})
		tx, e := fsm.NewTransaction(blsPrivateKey, &fsm.MessageChangeParameter{
			ParameterSpace: fsm.ParamSpaceCons + "|" + fsm.ParamSpaceFee + "|" + fsm.ParamSpaceVal + "|" + fsm.ParamSpaceGov,
			ParameterKey:   fsm.ParamProtocolVersion,
			ParameterValue: a,
			StartHeight:    1,
			EndHeight:      1000,
			Signer:         []byte(strings.Repeat("F", 20)),
		}, 1, 1, 10000, 1, "example")
		if e != nil {
			log.Fatal(e.Error())
		}
		jsonBytes, e := lib.MarshalJSONIndent(tx)
		if e != nil {
			log.Fatal(e.Error())
		}
		if err = proposals.Add(jsonBytes, true); err != nil {
			log.Fatal(err.Error())
		}
		if err = proposals.SaveToFile(dataDirPath); err != nil {
			log.Fatal(err.Error())
		}
	}
	// load the private key object
	var err error
	privateValKey, err = crypto.ReadValidatorKey(privateValKeyPath)
	if err != nil {
		log.Fatal(err.Error())
	}
	// make the poll.json file if missing
	if _, err = os.Stat(filepath.Join(dataDirPath, lib.PollsFilePath)); errors.Is(err, os.ErrNotExist) {
		log.Infof("Creating %s file", lib.PollsFilePath)
		// create an example poll
		examplePollHash := crypto.HashString([]byte("example"))
		polls := &fsm.ActivePolls{
			Polls: map[string]map[string]bool{
				examplePollHash: {privateValKey.PublicKey().Address().String(): true},
			},
			PollMeta: map[string]*fsm.StartPoll{
				examplePollHash: {
					StartPoll: examplePollHash,
					Url:       "https://forum.cnpy.network/something",
					EndHeight: 1000000000000,
				},
			},
		}
		if err = polls.SaveToFile(dataDirPath); err != nil {
			log.Fatal(err.Error())
		}
	}
	// create the genesis file if missing
	genesisFilePath := filepath.Join(dataDirPath, lib.GenesisFilePath)
	if _, err = os.Stat(genesisFilePath); errors.Is(err, os.ErrNotExist) {
		log.Infof("Creating %s file", lib.GenesisFilePath)
		WriteDefaultGenesisFile(privateValKey, genesisFilePath)
	}
	// load the config object
	c, err = lib.NewConfigFromFile(configFilePath)
	if err != nil {
		log.Fatal(err.Error())
	}
	// if the external address is passed as a flag, it takes precedence over the file config
	if externalAddressFlag != "" {
		c.ExternalAddress = externalAddressFlag
	}
	// set the data-directory
	c.DataDirPath = dataDirPath
	return
}

func WriteDefaultGenesisFile(validatorPrivateKey crypto.PrivateKeyI, genesisFilePath string) {
	consPubKey := validatorPrivateKey.PublicKey()
	addr := consPubKey.Address()
	j := &fsm.GenesisState{
		Time:     uint64(time.Now().UnixMicro()),
		Accounts: []*fsm.Account{{Address: addr.Bytes(), Amount: 1000000}},
		Validators: []*fsm.Validator{{
			Address:      addr.Bytes(),
			PublicKey:    consPubKey.Bytes(),
			Committees:   []uint64{lib.CanopyChainId},
			NetAddress:   "tcp://localhost",
			StakedAmount: 1000000000000,
			Output:       addr.Bytes(),
			Compound:     true,
		}},
		Params: fsm.DefaultParams(),
	}
	if _, quantum := validatorPrivateKey.(*crypto.FNDSA1024PrivateKey); quantum {
		j.Params.Consensus.ProtocolVersion = fsm.NewProtocolVersion(0, fsm.QuantumOperatorVersion)
	}
	bz, _ := json.MarshalIndent(j, "", "  ")
	if err := os.WriteFile(genesisFilePath, bz, 0777); err != nil {
		panic(err)
	}
}

func WriteValidatorKeyToFile(dataDirPath string, log lib.LoggerI) error {
	privateValKeyPath := filepath.Join(dataDirPath, lib.ValKeyPath)
	validatorKey, err := crypto.NewFNDSA1024PrivateKey()
	if err != nil {
		return err
	}
	log.Infof("Creating %s file", lib.ValKeyPath)
	if err := crypto.PrivateKeyToFile(validatorKey, privateValKeyPath); err != nil {
		return err
	}
	pwd = getFirstPassword(log)
	// allow flag config to skip initial nickname
	if nick == "" {
		// get nickname from the user
		log.Infof("Enter nickname for your new private key:")
		_, e := fmt.Scanln(&nick)
		if e != nil {
			return e
		}
	}
	// load the keystore from file
	k, e := crypto.NewKeystoreFromFile(dataDirPath)
	if e != nil {
		return e
	}
	// import the validator key
	address, e := k.ImportRaw(validatorKey.Bytes(), pwd, crypto.ImportRawOpts{
		Nickname: nick,
	})
	if e != nil {
		return e
	}
	// save keystore to the file
	if e = k.SaveToFile(dataDirPath); e != nil {
		return e
	}
	log.Infof("Imported validator key %s to keystore", address)
	return nil
}

func confirm(prompt string) bool {
	fmt.Printf("%s [y/N]: ", prompt)
	reader := bufio.NewReader(os.Stdin)
	resp, _ := reader.ReadString('\n')
	resp = strings.ToLower(strings.TrimSpace(resp))
	return resp == "y" || resp == "yes"
}

func writeToConsole(a any, err error) {
	if err != nil {
		l.Fatal(err.Error())
	}
	switch a.(type) {
	case int, uint32, uint64:
		p := message.NewPrinter(language.English)
		if _, err := p.Printf("%d\n", a); err != nil {
			l.Fatal(err.Error())
		}
	case string, *string:
		fmt.Println(a)
	default:
		s, err := lib.MarshalJSONIndentString(a)
		if err != nil {
			l.Fatal(err.Error())
		}
		fmt.Println(s)
	}
}

// AUTO COMPLETE CODE BELOW

var autoCompleteCmd = &cobra.Command{
	Use:   "auto-complete",
	Short: "auto-complete generation and installation (for zsh and bash)",
}

var autoCompleteInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "automatically installs shell completion",
	Run: func(cmd *cobra.Command, args []string) {
		shell := detectShell()
		if shell == "" {
			writeToConsole(nil, errors.New("can't detect shell (only zsh or bash is supported)"))
			return
		}
		completionScript, profileFile := "", ""

		switch shell {
		case "bash":
			profileFile = getBashProfile()
			completionScript = `
canopy auto-complete generate > ~/.canopy-completion.sh

# Ensure completion script is sourced only once
if ! grep -q 'source ~/.canopy-completion.sh' ` + profileFile + `; then
    echo 'source ~/.canopy-completion.sh' >> ` + profileFile + `
fi`
		case "zsh":
			profileFile = "~/.zshrc"
			completionScript = `
mkdir -p ~/.zsh/completions
canopy auto-complete generate > ~/.zsh/completions/_canopy

# Ensure fpath is set only once
if ! grep -q 'fpath=(~/.zsh/completions $fpath)' ` + profileFile + `; then
    echo 'fpath=(~/.zsh/completions $fpath)' >> ` + profileFile + `
fi

# Ensure compinit is set only once
if ! grep -q 'autoload -Uz compinit && compinit' ` + profileFile + `; then
    echo 'autoload -Uz compinit && compinit' >> ` + profileFile + `
fi`
		default:
			writeToConsole(nil, errors.New("unsupported shell (only zsh or bash is supported)"))
			return
		}
		writeToConsole(fmt.Sprintf("Installing completion for: %s", shell), nil)
		err := exec.Command("sh", "-c", completionScript).Run()
		if err != nil {
			writeToConsole(nil, fmt.Errorf("error setting up completion:, %s", err.Error()))
		} else {
			writeToConsole(fmt.Sprintf("Completion installed. Restart your shell or run `source %s%s", profileFile, "`"), nil)
		}
	},
}

var generateCompleteCmd = &cobra.Command{
	Use:   "generate",
	Short: "generate completion script",
	Run: func(cmd *cobra.Command, args []string) {
		switch detectShell() {
		case "bash":
			rootCmd.GenBashCompletion(os.Stdout)
		case "zsh":
			rootCmd.GenZshCompletion(os.Stdout)
		default:
			cmd.Println("Unsupported shell. Use: bash or zsh")
		}
	},
}

func detectShell() string {
	shell := os.Getenv("SHELL")
	if strings.Contains(shell, "bash") {
		return "bash"
	} else if strings.Contains(shell, "zsh") {
		return "zsh"
	} else if strings.Contains(shell, "fish") {
		return "fish"
	}
	return ""
}

func getBashProfile() string {
	if _, err := os.Stat(os.Getenv("HOME") + "/.bashrc"); err == nil {
		return "~/.bashrc"
	}
	return "~/.bash_profile"
}
