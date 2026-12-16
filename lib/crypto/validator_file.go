package crypto

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// ReadValidatorKey accepts the hex-string JSON used by both validator schemes.
func ReadValidatorKey(path string) (PrivateKeyI, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var encoded string
	if err = json.Unmarshal(data, &encoded); err != nil {
		return nil, err
	}
	key, err := NewPrivateKeyFromString(encoded)
	if err != nil {
		return nil, err
	}
	switch key.(type) {
	case *BLS12381PrivateKey, *FNDSA1024PrivateKey:
		return key, nil
	default:
		return nil, errors.New("unsupported validator signing key")
	}
}

// LoadOrCreateQuantumValidatorKey publishes a complete, owner-only key exactly once,
// even if node startup and an admin command initialize the same directory concurrently.
func LoadOrCreateQuantumValidatorKey(path string) (*FNDSA1024PrivateKey, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key, err := NewFNDSA1024PrivateKey()
		if err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".validator-key-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(tmp.Name())
		if err = json.NewEncoder(tmp).Encode(key); err == nil {
			err = tmp.Sync()
		}
		closeErr := tmp.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err = os.Link(tmp.Name(), path); err == nil {
			return key.(*FNDSA1024PrivateKey), nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	var key FNDSA1024PrivateKey
	if err = json.Unmarshal(data, &key); err != nil {
		return nil, err
	}
	return &key, nil
}
