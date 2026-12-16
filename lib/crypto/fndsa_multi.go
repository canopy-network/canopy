package crypto

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/bits"
	"slices"

	"google.golang.org/protobuf/proto"
)

// SignatureBundle stores the signatures in ascending bitmap order. Consensus permits
// BLS and FN-DSA keys; an FN-DSA account additionally enforces its threshold.
type SignatureBundle struct {
	keys       [][]byte
	publicKeys []PublicKeyI
	threshold  uint32
	bitmap     []byte
	signatures [][]byte
}

func NewConsensusSignatureBundle(keys [][]byte) (*SignatureBundle, error) {
	return newSignatureBundle(keys, 0)
}

// NewAccountMultiFNDSA sorts keys lexicographically. AddSigner indices refer to this canonical order.
func NewAccountMultiFNDSA(keys [][]byte, threshold uint32) (*SignatureBundle, error) {
	if threshold == 0 {
		return nil, errAccountAuthThreshold
	}
	policy := &MultiPublicKey{PublicKeys: keys, Threshold: threshold, Bitmap: make([]byte, MaxBitmapSize(uint64(len(keys))))}
	if proto.Size(policy) > maxMultiPublicKeyBytes {
		return nil, errors.New("FN-DSA multisig policy exceeds encoded key size limit")
	}
	keys = slices.Clone(keys)
	slices.SortFunc(keys, bytes.Compare)
	return newSignatureBundle(keys, threshold)
}

func newSignatureBundle(keys [][]byte, threshold uint32) (*SignatureBundle, error) {
	if len(keys) == 0 || uint64(threshold) > uint64(len(keys)) {
		return nil, errors.New("invalid bundle signer set or threshold")
	}
	m := &SignatureBundle{publicKeys: make([]PublicKeyI, len(keys)), keys: make([][]byte, len(keys)), threshold: threshold}
	seen := make(map[string]struct{}, len(keys))
	for i, raw := range keys {
		var key PublicKeyI
		var err error
		if threshold == 0 && len(raw) == BLS12381PubKeySize {
			key, err = BytesToBLS12381Public(raw)
		} else {
			key, err = BytesToFNDSA1024PublicKey(raw)
		}
		if err != nil {
			return nil, err
		}
		if _, ok := seen[string(raw)]; ok {
			return nil, errors.New("duplicate bundle signer")
		}
		seen[string(raw)] = struct{}{}
		m.keys[i] = bytes.Clone(raw)
		m.publicKeys[i] = key
	}
	m.Reset()
	return m, nil
}

func (m *SignatureBundle) Threshold() uint32 { return m.threshold }
func (m *SignatureBundle) PublicKeys() []PublicKeyI {
	keys := make([]PublicKeyI, len(m.keys))
	for i, k := range m.keys {
		keys[i], _ = NewPublicKeyFromBytes(k)
	}
	return keys
}
func (m *SignatureBundle) Address() AddressI {
	keys := slices.Clone(m.keys)
	slices.SortFunc(keys, bytes.Compare)
	h := Hasher()
	h.Write([]byte("canopy/FN-DSA-1024/multisig/v1"))
	h.Write(binary.BigEndian.AppendUint32(nil, m.threshold))
	for _, k := range keys {
		h.Write(k)
	}
	return Address(h.Sum(nil)[:AddressSize])
}
func (m *SignatureBundle) Bytes() []byte {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&MultiPublicKey{PublicKeys: m.keys, Bitmap: m.bitmap, Threshold: m.threshold, IndividualSignatures: m.threshold == 0})
	return b
}
func (m *SignatureBundle) String() string { return hex.EncodeToString(m.Bytes()) }
func (m *SignatureBundle) Equals(other PublicKeyI) bool {
	k, ok := other.(*SignatureBundle)
	return ok && m.Address().Equals(k.Address())
}
func (m *SignatureBundle) MarshalJSON() ([]byte, error) { return json.Marshal(m.String()) }
func (m *SignatureBundle) UnmarshalJSON(data []byte) error {
	return decodeKeyJSON(data, m, func(raw []byte) (*SignatureBundle, error) {
		key, err := NewPublicKeyFromBytes(raw)
		if err != nil {
			return nil, err
		}
		k, ok := key.(*SignatureBundle)
		if !ok {
			return nil, errors.New("expected FN-DSA multisig key")
		}
		return k, nil
	})
}
func (m *SignatureBundle) Copy() MultiPublicKeyI {
	return &SignatureBundle{m.keys, m.publicKeys, m.threshold, bytes.Clone(m.bitmap), slices.Clone(m.signatures)}
}
func (m *SignatureBundle) Reset() {
	m.bitmap = make([]byte, MaxBitmapSize(uint64(len(m.keys))))
	m.signatures = make([][]byte, len(m.keys))
}
func (m *SignatureBundle) Bitmap() []byte { return bytes.Clone(m.bitmap) }
func (m *SignatureBundle) SetBitmap(b []byte) error {
	if len(b) != len(m.bitmap) || len(b) == 0 || (len(m.keys)%8 != 0 && b[len(b)-1]>>(len(m.keys)%8) != 0) {
		return errors.New("invalid bundle signer bitmap")
	}
	copy(m.bitmap, b)
	clear(m.signatures)
	return nil
}
func (m *SignatureBundle) SignerEnabledAt(i int) (bool, error) {
	if i < 0 || i >= len(m.keys) {
		return false, errors.New("invalid bundle signer index")
	}
	return m.bitmap[i/8]&(1<<(i%8)) != 0, nil
}

// ConsensusSignatureSize returns the signature size for a consensus public key encoding, or zero for an unknown length.
func ConsensusSignatureSize(publicKey []byte) int {
	switch len(publicKey) {
	case BLS12381PubKeySize:
		return BLS12381SignatureSize
	case FNDSA1024PubKeySize:
		return FNDSA1024SignatureSize
	default:
		return 0
	}
}

func (m *SignatureBundle) AddSigner(sig []byte, i int) error {
	if i < 0 || i >= len(m.keys) || len(sig) != ConsensusSignatureSize(m.keys[i]) {
		return errors.New("invalid bundle signer index or signature size")
	}
	m.signatures[i] = bytes.Clone(sig)
	m.bitmap[i/8] |= 1 << (i % 8)
	return nil
}
func BitmapSignerCount(bitmap []byte) (count int) {
	for _, b := range bitmap {
		count += bits.OnesCount8(b)
	}
	return
}
func (m *SignatureBundle) AggregateSignatures() ([]byte, error) {
	for i, sig := range m.signatures {
		if enabled, _ := m.SignerEnabledAt(i); enabled && sig == nil {
			return nil, errors.New("missing signer signature")
		}
	}
	bundle := bytes.Join(m.signatures, nil)
	if len(bundle) == 0 {
		return nil, errors.New("empty signature bundle")
	}
	return bundle, nil
}
func (m *SignatureBundle) VerifyBytes(msg, bundle []byte) bool {
	count := BitmapSignerCount(m.bitmap)
	if count == 0 || uint32(count) < m.threshold {
		return false
	}
	for i, key := range m.publicKeys {
		if enabled, _ := m.SignerEnabledAt(i); enabled {
			size := ConsensusSignatureSize(m.keys[i])
			if len(bundle) < size || !key.VerifyBytes(msg, bundle[:size]) {
				return false
			}
			bundle = bundle[size:]
		}
	}
	return len(bundle) == 0
}
