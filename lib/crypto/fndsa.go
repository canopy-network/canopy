package crypto

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/pornin/go-fn-dsa/fndsa"
)

// These encodings are pinned to go-fn-dsa v0.3.0, a prestandard FN-DSA profile.
const (
	fnDSALogN              = 10
	fnDSASeedTag           = 0x5a
	FNDSA1024PrivKeySize   = 33 // Canopy seed encoding: tag followed by the 32 KeyGen entropy bytes
	FNDSA1024PubKeySize    = 1793
	FNDSA1024SignatureSize = 1280
)

type FNDSA1024PrivateKey struct {
	seed       []byte
	signingKey []byte
	publicKey  []byte
}

type FNDSA1024PublicKey struct{ key []byte }

func NewFNDSA1024PrivateKey() (PrivateKeyI, error) {
	seed := make([]byte, FNDSA1024PrivKeySize)
	seed[0] = fnDSASeedTag
	rand.Read(seed[1:])
	return BytesToFNDSA1024PrivateKey(seed)
}

func BytesToFNDSA1024PrivateKey(seed []byte) (*FNDSA1024PrivateKey, error) {
	if len(seed) != FNDSA1024PrivKeySize || seed[0] != fnDSASeedTag {
		return nil, errors.New("invalid FN-DSA-1024 private key seed")
	}
	sk, pk, err := fndsa.KeyGen(fnDSALogN, bytes.NewReader(seed[1:]))
	if err != nil {
		return nil, err
	}
	return &FNDSA1024PrivateKey{bytes.Clone(seed), sk, pk}, nil
}

func BytesToFNDSA1024PublicKey(raw []byte) (*FNDSA1024PublicKey, error) {
	if len(raw) != FNDSA1024PubKeySize || raw[0] != fnDSALogN {
		return nil, errors.New("invalid FN-DSA-1024 public key")
	}
	// v0.3.0 encodes 1024 coefficients modulo 12289 as packed little-endian 14-bit integers.
	var acc uint32
	var bits uint
	for _, b := range raw[1:] {
		acc |= uint32(b) << bits
		bits += 8
		if bits >= 14 {
			if acc&0x3fff >= 12289 {
				return nil, errors.New("invalid FN-DSA public key coefficient")
			}
			acc >>= 14
			bits -= 14
		}
	}
	return &FNDSA1024PublicKey{bytes.Clone(raw)}, nil
}

func (p *FNDSA1024PrivateKey) Bytes() []byte { return bytes.Clone(p.seed) }
func (p *FNDSA1024PrivateKey) PublicKey() PublicKeyI {
	return &FNDSA1024PublicKey{bytes.Clone(p.publicKey)}
}
func (p *FNDSA1024PrivateKey) Sign(msg []byte) []byte {
	// Pure FN-DSA, empty domain context, OS randomness.
	sig, err := fndsa.Sign(nil, p.signingKey, nil, 0, msg)
	if err != nil {
		return nil
	}
	return sig
}
func (p *FNDSA1024PrivateKey) Equals(other PrivateKeyI) bool {
	k, ok := other.(*FNDSA1024PrivateKey)
	return ok && subtle.ConstantTimeCompare(p.seed, k.seed) == 1
}
func (p *FNDSA1024PrivateKey) String() string               { return hex.EncodeToString(p.seed) }
func (p *FNDSA1024PrivateKey) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }
func (p *FNDSA1024PrivateKey) UnmarshalJSON(data []byte) error {
	return decodeKeyJSON(data, p, BytesToFNDSA1024PrivateKey)
}

func (p *FNDSA1024PublicKey) Bytes() []byte     { return bytes.Clone(p.key) }
func (p *FNDSA1024PublicKey) Address() AddressI { return Address(ShortHash(p.key)) }
func (p *FNDSA1024PublicKey) VerifyBytes(msg, sig []byte) bool {
	return fndsa.Verify(p.key, nil, 0, msg, sig)
}
func (p *FNDSA1024PublicKey) Equals(other PublicKeyI) bool {
	k, ok := other.(*FNDSA1024PublicKey)
	return ok && bytes.Equal(p.key, k.key)
}
func (p *FNDSA1024PublicKey) String() string               { return hex.EncodeToString(p.key) }
func (p *FNDSA1024PublicKey) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }
func (p *FNDSA1024PublicKey) UnmarshalJSON(data []byte) error {
	return decodeKeyJSON(data, p, BytesToFNDSA1024PublicKey)
}

func decodeKeyJSON[T any](data []byte, dst *T, decode func([]byte) (*T, error)) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return err
	}
	key, err := decode(raw)
	if err == nil {
		*dst = *key
	}
	return err
}
