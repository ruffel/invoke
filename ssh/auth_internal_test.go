package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// newTestSigner generates a fresh key and returns it as a signer.
func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	return signer
}

// fingerprints names each signer's key, for comparing orders.
func fingerprints(signers []ssh.Signer) []string {
	out := make([]string, 0, len(signers))
	for _, s := range signers {
		out = append(out, ssh.FingerprintSHA256(s.PublicKey()))
	}

	return out
}

// TestSignersAloneAreEnoughToAuthenticate checks a hop configured with
// nothing but in-memory keys has a method to offer, the one publickey
// method that carries them.
func TestSignersAloneAreEnoughToAuthenticate(t *testing.T) {
	t.Parallel()

	methods, closer, err := authMethods(&Config{Signers: []ssh.Signer{newTestSigner(t)}})
	require.NoError(t, err)
	assert.Nil(t, closer, "no agent was asked")
	assert.Len(t, methods, 1, "the signers make one publickey method")
}

// TestSignersFollowTheKeyFile checks the order in-memory keys are pooled
// in without a server to watch it: after the key file, in the order given.
func TestSignersFollowTheKeyFile(t *testing.T) {
	t.Parallel()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	block, err := ssh.MarshalPrivateKey(priv, "invoke test key")
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))

	fileSigner, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	first, second := newTestSigner(t), newTestSigner(t)

	cfg := &Config{}
	WithSigners(first)(cfg)
	WithPrivateKey(path)(cfg)
	WithSigners(second)(cfg)

	signers, closer, skipped := publicKeySigners(cfg)
	require.Empty(t, skipped)
	assert.Nil(t, closer)
	assert.Equal(t, fingerprints([]ssh.Signer{fileSigner, first, second}), fingerprints(signers))
}

// TestWithSignersDoesNotShareState checks an option kept and applied to
// several configs gives each its own list, so one connection's signers
// never leak into another's.
func TestWithSignersDoesNotShareState(t *testing.T) {
	t.Parallel()

	opt := WithSigners(newTestSigner(t))

	a, b := &Config{}, &Config{}
	opt(a)
	WithSigners(newTestSigner(t))(a)
	opt(b)

	assert.Len(t, a.Signers, 2)
	assert.Len(t, b.Signers, 1)
}

// TestValidateRefusesBadSignersOnAHandBuiltConfig checks the nil check
// covers a Config built without the option, where it is most likely.
func TestValidateRefusesBadSignersOnAHandBuiltConfig(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Host:            "target",
		insecureHostKey: true,
		Jump: &Config{
			Host:            "jump",
			insecureHostKey: true,
			Signers:         []ssh.Signer{nil},
		},
	}

	assert.EqualError(t, cfg.validate(), `ssh: jump host "jump": signer 1 of 1 is nil`)
}
