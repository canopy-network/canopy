package crypto

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/pornin/go-fn-dsa/fndsa"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestFNDSA1024Account(t *testing.T) {
	key, err := NewFNDSA1024PrivateKey()
	require.NoError(t, err)
	sk, pk, err := fndsa.KeyGen(10, bytes.NewReader(key.Bytes()[1:]))
	require.NoError(t, err)
	require.Equal(t, pk, key.PublicKey().Bytes())
	require.Equal(t, ShortHash(pk), key.PublicKey().Address().Bytes())
	msg := []byte("account authorization")
	require.True(t, fndsa.Verify(pk, nil, 0, msg, key.Sign(msg)))
	sig, err := fndsa.Sign(nil, sk, nil, 0, msg)
	require.NoError(t, err)
	pub, err := NewPublicKeyFromString(key.PublicKey().String())
	require.NoError(t, err)
	require.True(t, pub.VerifyBytes(msg, sig))
	require.False(t, pub.VerifyBytes(nil, sig))

	store := NewKeystoreInMemory()
	address, err := store.ImportRaw(key.Bytes(), "test", ImportRawOpts{})
	require.NoError(t, err)
	restored, err := DecryptPrivateKey(store.AddressMap[address], []byte("test"))
	require.NoError(t, err)
	require.True(t, key.Equals(restored))
	require.True(t, pub.Equals(restored.PublicKey()))

	encoded, err := json.Marshal(key)
	require.NoError(t, err)
	var fromFile FNDSA1024PrivateKey
	require.NoError(t, json.Unmarshal(encoded, &fromFile))
	require.True(t, key.Equals(&fromFile))
	seed := key.Bytes()
	seed[0] = 0
	_, err = NewPrivateKeyFromBytes(seed)
	require.Error(t, err)
	pk[1], pk[2] = 0xff, 0xff
	_, err = NewPublicKeyFromBytes(pk)
	require.Error(t, err)
}

func TestFNDSA1024Multisig(t *testing.T) {
	keys := make([][]byte, 3)
	signers := make(map[string]PrivateKeyI)
	for i := range keys {
		key, err := NewFNDSA1024PrivateKey()
		require.NoError(t, err)
		keys[i] = key.PublicKey().Bytes()
		signers[string(keys[i])] = key
	}
	slices.SortFunc(keys, bytes.Compare)
	slices.Reverse(keys)
	consensus, err := NewConsensusSignatureBundle(keys)
	require.NoError(t, err)
	require.Equal(t, keys[0], consensus.PublicKeys()[0].Bytes())
	account, err := NewAccountMultiFNDSA(keys, 2)
	require.NoError(t, err)
	address := account.Address()
	require.Equal(t, keys[2], account.PublicKeys()[0].Bytes())
	_, err = NewAccountMultiFNDSA(keys, 0)
	require.Error(t, err)
	_, err = NewAccountMultiFNDSA(keys, 4)
	require.Error(t, err)
	_, err = NewConsensusSignatureBundle([][]byte{keys[0], keys[0]})
	require.Error(t, err)

	msg := []byte("multisig authorization")
	sigAt := func(i int) []byte { return signers[string(account.PublicKeys()[i].Bytes())].Sign(msg) }
	last, first := sigAt(2), sigAt(0)
	require.NoError(t, account.AddSigner(last, 2))
	partial, err := account.AggregateSignatures()
	require.NoError(t, err)
	require.False(t, account.VerifyBytes(msg, partial))
	require.NoError(t, account.AddSigner(first, 0))
	bundle, err := account.AggregateSignatures()
	require.NoError(t, err)
	require.Equal(t, append(bytes.Clone(first), last...), bundle)
	require.Equal(t, []byte{5}, account.Bitmap())
	require.True(t, address.Equals(account.Address()))
	require.True(t, account.VerifyBytes(msg, bundle))
	require.False(t, account.VerifyBytes(msg, partial))
	require.False(t, account.VerifyBytes(msg, append(bytes.Clone(bundle), 0)))
	require.False(t, account.VerifyBytes(msg, append(bytes.Clone(last), first...)))
	require.Error(t, account.AddSigner(last, 3))
	require.Error(t, account.AddSigner(last, -1))

	pub, err := NewPublicKeyFromBytes(account.Bytes())
	require.NoError(t, err)
	require.True(t, pub.VerifyBytes(msg, bundle))
	copyKey := account.Copy()
	require.Error(t, copyKey.SetBitmap([]byte{0x85}))
	require.NoError(t, copyKey.SetBitmap([]byte{3}))
	require.False(t, copyKey.VerifyBytes(msg, bundle))
	copyKey.Reset()
	require.False(t, copyKey.VerifyBytes(msg, nil))
	require.True(t, account.VerifyBytes(msg, bundle))

	for _, wire := range []*MultiPublicKey{
		{PublicKeys: keys, Bitmap: []byte{5}, Threshold: 2}, // noncanonical account order
		{PublicKeys: keys, Bitmap: []byte{0x80}},
		{PublicKeys: keys, Bitmap: []byte{1, 0}},
		{PublicKeys: [][]byte{keys[0], keys[0]}, Bitmap: []byte{3}, Threshold: 2},
	} {
		raw, err := proto.Marshal(wire)
		require.NoError(t, err)
		_, err = NewPublicKeyFromBytes(raw)
		require.Error(t, err)
	}
}
