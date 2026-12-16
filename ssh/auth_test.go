package ssh_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// newClientKey generates a fresh client key pair: the private half for
// the client side, the public half for the server to authorize.
func newClientKey(t *testing.T) (ed25519.PrivateKey, xssh.PublicKey) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "client key")

	signer, err := xssh.NewSignerFromKey(priv)
	require.NoError(t, err, "client signer")

	return priv, signer.PublicKey()
}

// writeKeyFile writes priv in OpenSSH PEM form, encrypted when a
// passphrase is given, and returns its path.
func writeKeyFile(t *testing.T, priv ed25519.PrivateKey, passphrase string) string {
	t.Helper()

	var (
		block *pem.Block
		err   error
	)

	if passphrase == "" {
		block, err = xssh.MarshalPrivateKey(priv, "invoke test key")
	} else {
		block, err = xssh.MarshalPrivateKeyWithPassphrase(priv, "invoke test key", []byte(passphrase))
	}

	require.NoError(t, err, "marshal key")

	path := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600), "write key")

	return path
}

// dialWithAuth connects to the server with the given authentication
// options and nothing else — no password to fall back on, so the method
// under test is the one that must have worked.
func dialWithAuth(t *testing.T, srv *testServer, opts ...ssh.Option) *ssh.Environment {
	t.Helper()

	base := []ssh.Option{
		ssh.WithPort(srv.port()),
		ssh.WithUser("tester"),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(srv.hostKey)),
	}

	env, err := ssh.New(t.Context(), srv.host(), append(base, opts...)...)
	require.NoError(t, err)

	t.Cleanup(func() { _ = env.Close() })

	return env
}

// runEcho proves a connection is genuinely usable, not merely opened.
func runEcho(t *testing.T, env *ssh.Environment) {
	t.Helper()

	out, result, err := runOutput(t, env, invoke.New("echo", "authenticated"))
	require.NoError(t, err)
	require.Equal(t, 0, result.ExitCode)
	assert.Equal(t, "authenticated", strings.TrimSpace(out))
}

// TestPrivateKeyAuthentication covers the dominant real-world way in: a
// key file on disk, plain or passphrase-protected, with no password
// configured at all.
func TestPrivateKeyAuthentication(t *testing.T) {
	t.Parallel()

	t.Run("plain key file", func(t *testing.T) {
		t.Parallel()

		priv, pub := newClientKey(t)
		srv := startTestServer(t, withAuthorizedKey(pub))

		env := dialWithAuth(t, srv, ssh.WithPrivateKey(writeKeyFile(t, priv, "")))
		runEcho(t, env)
	})

	t.Run("passphrase-protected key file", func(t *testing.T) {
		t.Parallel()

		const passphrase = "open sesame"

		priv, pub := newClientKey(t)
		srv := startTestServer(t, withAuthorizedKey(pub))

		env := dialWithAuth(t, srv,
			ssh.WithPrivateKey(writeKeyFile(t, priv, passphrase)),
			ssh.WithPrivateKeyPassphrase(passphrase))
		runEcho(t, env)
	})
}

// TestPrivateKeyProblemsAreNamed pins what a caller hears when their
// only configured method cannot be assembled: the reason, by name,
// before anything is dialed.
func TestPrivateKeyProblemsAreNamed(t *testing.T) {
	t.Parallel()

	t.Run("missing key file", func(t *testing.T) {
		t.Parallel()

		_, err := ssh.New(t.Context(), "127.0.0.1",
			ssh.WithUser("tester"),
			ssh.WithPrivateKey(filepath.Join(t.TempDir(), "absent")),
			ssh.WithInsecureIgnoreHostKey())
		require.Error(t, err, "an unreadable only-method cannot connect")

		assert.Contains(t, err.Error(), "no usable authentication method")
		assert.Contains(t, err.Error(), "reading private key")
	})

	t.Run("wrong passphrase", func(t *testing.T) {
		t.Parallel()

		priv, _ := newClientKey(t)
		path := writeKeyFile(t, priv, "right")

		_, err := ssh.New(t.Context(), "127.0.0.1",
			ssh.WithUser("tester"),
			ssh.WithPrivateKey(path),
			ssh.WithPrivateKeyPassphrase("wrong"),
			ssh.WithInsecureIgnoreHostKey())
		require.Error(t, err, "an undecryptable only-method cannot connect")

		assert.Contains(t, err.Error(), "no usable authentication method")
		assert.Contains(t, err.Error(), "parsing private key")
	})
}

// startAgent serves a keyring holding the given keys over a unix socket
// and returns the socket path for SSH_AUTH_SOCK. Pointing that variable
// at it takes t.Setenv, which forbids t.Parallel, so every test using it
// stays serial.
func startAgent(t *testing.T, keys ...ed25519.PrivateKey) string {
	t.Helper()

	keyring := agent.NewKeyring()
	for _, key := range keys {
		require.NoError(t, keyring.Add(agent.AddedKey{PrivateKey: key}), "seed agent")
	}

	// A dedicated short temp dir: unix socket paths have a low length
	// limit, and t.TempDir carries the whole test name.
	dir, err := os.MkdirTemp("", "invoke-agent") //nolint:usetesting // t.TempDir embeds the test name; socket paths have a low length limit.
	require.NoError(t, err)

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "agent.sock")

	listener, err := net.Listen("unix", socket) //nolint:noctx // Test listener.
	require.NoError(t, err, "agent socket")

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			go func() { _ = agent.ServeAgent(keyring, conn) }()
		}
	}()

	return socket
}

// TestAgentAuthentication runs a real signing round-trip: a keyring
// agent served over a unix socket, the provider connecting to it, and the
// server accepting the agent-held key.
func TestAgentAuthentication(t *testing.T) {
	t.Parallel()

	priv, pub := newClientKey(t)
	srv := startTestServer(t, withAuthorizedKey(pub))

	env := dialWithAuth(t, srv, ssh.WithAgentSocket(startAgent(t, priv)))
	runEcho(t, env)
}

// TestAgentIsFoundThroughSSHAuthSock checks WithAgent finds the agent the
// environment names, which is where an agent is looked for when no socket
// is given.
func TestAgentIsFoundThroughSSHAuthSock(t *testing.T) {
	priv, pub := newClientKey(t)
	srv := startTestServer(t, withAuthorizedKey(pub))

	t.Setenv("SSH_AUTH_SOCK", startAgent(t, priv))

	env := dialWithAuth(t, srv, ssh.WithAgent())
	runEcho(t, env)
}

// TestAgentSocketWinsOverSSHAuthSock checks a socket named explicitly is
// the agent asked, whatever SSH_AUTH_SOCK names: choosing an agent is
// what the option is for.
func TestAgentSocketWinsOverSSHAuthSock(t *testing.T) {
	priv, pub := newClientKey(t)
	srv := startTestServer(t, withAuthorizedKey(pub))

	// The environment's agent holds no keys, so a connection that asked it
	// would fail.
	t.Setenv("SSH_AUTH_SOCK", startAgent(t))

	env := dialWithAuth(t, srv, ssh.WithAgentSocket(startAgent(t, priv)))
	runEcho(t, env)
}

// TestAgentKeysAreOfferedAlongsideAKeyFile pins that naming a key file
// does not silence the agent. The protocol calls both "publickey", and a
// client offers each method name once, so were the two registered
// separately the agent would go unasked whenever the file key was
// refused — the everyday case of a stale key on disk and the current
// one in the agent.
func TestAgentKeysAreOfferedAlongsideAKeyFile(t *testing.T) {
	t.Parallel()

	stalePriv, stalePub := newClientKey(t)
	currentPriv, currentPub := newClientKey(t)
	srv := startTestServer(t, withAuthorizedKey(currentPub))

	env := dialWithAuth(t, srv,
		ssh.WithPrivateKey(writeKeyFile(t, stalePriv, "")),
		ssh.WithAgentSocket(startAgent(t, currentPriv)))
	runEcho(t, env)

	assert.Equal(t, []string{
		"publickey " + xssh.FingerprintSHA256(stalePub),
		"publickey " + xssh.FingerprintSHA256(currentPub),
	}, srv.authSeen(), "one connection offered the file key, was refused, and went on to the agent's key")
}

// TestAnUnsetAgentIsNamed pins what a caller hears when the agent is their
// only configured method and the environment names none.
func TestAnUnsetAgentIsNamed(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")

	_, err := ssh.New(t.Context(), "127.0.0.1",
		ssh.WithUser("tester"),
		ssh.WithAgent(),
		ssh.WithInsecureIgnoreHostKey())
	require.Error(t, err, "an unreachable only-method cannot connect")

	assert.Contains(t, err.Error(), "no usable authentication method")
	assert.Contains(t, err.Error(), "SSH_AUTH_SOCK is unset")
}

// TestAnEmptyAgentIsNamed pins what a caller hears when the agent is their
// only configured method and it holds no key.
func TestAnEmptyAgentIsNamed(t *testing.T) {
	t.Parallel()

	_, err := ssh.New(t.Context(), "127.0.0.1",
		ssh.WithUser("tester"),
		ssh.WithAgentSocket(startAgent(t)),
		ssh.WithInsecureIgnoreHostKey())
	require.Error(t, err, "an empty only-method cannot connect")

	assert.Contains(t, err.Error(), "no usable authentication method")
	assert.Contains(t, err.Error(), "agent holds no keys")
}

// TestPublicKeysAreOfferedBeforeThePassword pins the order, which is
// OpenSSH's: a caller who sets both has the key tried first, and the
// password is sent only when no key was accepted — never to a host that
// would have taken the key.
func TestPublicKeysAreOfferedBeforeThePassword(t *testing.T) {
	t.Parallel()

	t.Run("an accepted key keeps the password off the wire", func(t *testing.T) {
		t.Parallel()

		priv, pub := newClientKey(t)
		srv := startTestServer(t, withAuthorizedKey(pub))

		// The password is given first to show that option order does not
		// decide.
		env := dialWithAuth(t, srv,
			ssh.WithPassword(testPassword),
			ssh.WithPrivateKey(writeKeyFile(t, priv, "")))
		runEcho(t, env)

		assert.Equal(t, []string{"publickey " + xssh.FingerprintSHA256(pub)}, srv.authSeen(),
			"a valid password was configured and never sent: the key logged in first")
	})

	t.Run("a refused key falls through to the password", func(t *testing.T) {
		t.Parallel()

		priv, pub := newClientKey(t)
		_, other := newClientKey(t)
		srv := startTestServer(t, withAuthorizedKey(other))

		env := dialWithAuth(t, srv,
			ssh.WithPrivateKey(writeKeyFile(t, priv, "")),
			ssh.WithPassword(testPassword))
		runEcho(t, env)

		assert.Equal(t, []string{"publickey " + xssh.FingerprintSHA256(pub), "password"}, srv.authSeen(),
			"the password is the fallback, tried only once the key was refused")
	})
}

// newCertSigner issues an SSH user certificate for priv, signed by a fresh
// certificate authority, and returns a signer that offers it.
func newCertSigner(t *testing.T, priv ed25519.PrivateKey) xssh.Signer {
	t.Helper()

	signer, err := xssh.NewSignerFromKey(priv)
	require.NoError(t, err, "client signer")

	_, caPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "CA key")

	ca, err := xssh.NewSignerFromKey(caPriv)
	require.NoError(t, err, "CA signer")

	cert := &xssh.Certificate{
		Key:             signer.PublicKey(),
		CertType:        xssh.UserCert,
		KeyId:           "invoke test certificate",
		ValidPrincipals: []string{"tester"},
		ValidBefore:     xssh.CertTimeInfinity,
	}
	require.NoError(t, cert.SignCert(rand.Reader, ca), "sign certificate")

	certSigner, err := xssh.NewCertSigner(cert, signer)
	require.NoError(t, err, "certificate signer")

	return certSigner
}

// TestSignerAuthentication covers keys that never touch the disk: one
// parsed from PEM bytes, as a caller reading a secrets manager would, and
// a user certificate, which no key file option could express.
func TestSignerAuthentication(t *testing.T) {
	t.Parallel()

	t.Run("key parsed from memory", func(t *testing.T) {
		t.Parallel()

		priv, pub := newClientKey(t)
		srv := startTestServer(t, withAuthorizedKey(pub))

		block, err := xssh.MarshalPrivateKey(priv, "invoke test key")
		require.NoError(t, err, "marshal key")

		signer, err := xssh.ParsePrivateKey(pem.EncodeToMemory(block))
		require.NoError(t, err, "parse key")

		env := dialWithAuth(t, srv, ssh.WithSigners(signer))
		runEcho(t, env)
	})

	t.Run("user certificate", func(t *testing.T) {
		t.Parallel()

		priv, _ := newClientKey(t)
		signer := newCertSigner(t, priv)

		// The test server authorizes by exact bytes, so authorizing the
		// certificate proves the certificate, not the bare key, was offered.
		srv := startTestServer(t, withAuthorizedKey(signer.PublicKey()))

		env := dialWithAuth(t, srv, ssh.WithSigners(signer))
		runEcho(t, env)
	})
}

// TestSignersAreOfferedBetweenTheKeyFileAndTheAgent pins where in-memory
// keys sit in the order [ssh.Config] documents, and that they share the
// one publickey method with the others: a refused signer does not stop
// the agent being asked.
func TestSignersAreOfferedBetweenTheKeyFileAndTheAgent(t *testing.T) {
	t.Parallel()

	filePriv, filePub := newClientKey(t)
	firstPriv, firstPub := newClientKey(t)
	secondPriv, secondPub := newClientKey(t)
	agentPriv, agentPub := newClientKey(t)
	srv := startTestServer(t, withAuthorizedKey(agentPub))

	first, err := xssh.NewSignerFromKey(firstPriv)
	require.NoError(t, err)

	second, err := xssh.NewSignerFromKey(secondPriv)
	require.NoError(t, err)

	// The agent and the signers are named before the key file, and the
	// signers over two calls, to show neither option order decides.
	env := dialWithAuth(t, srv,
		ssh.WithAgentSocket(startAgent(t, agentPriv)),
		ssh.WithSigners(first),
		ssh.WithSigners(second),
		ssh.WithPrivateKey(writeKeyFile(t, filePriv, "")))
	runEcho(t, env)

	assert.Equal(t, []string{
		"publickey " + xssh.FingerprintSHA256(filePub),
		"publickey " + xssh.FingerprintSHA256(firstPub),
		"publickey " + xssh.FingerprintSHA256(secondPub),
		"publickey " + xssh.FingerprintSHA256(agentPub),
	}, srv.authSeen(), "key file, then the signers as given, then the agent")
}

// TestJumpHostAuthenticatesWithSigners checks a hop takes signers like
// any other credential, independently of the target's.
func TestJumpHostAuthenticatesWithSigners(t *testing.T) {
	t.Parallel()

	jumpPriv, jumpPub := newClientKey(t)
	jump := startTestServer(t, withAuthorizedKey(jumpPub))
	target := startTestServer(t)

	jumpSigner, err := xssh.NewSignerFromKey(jumpPriv)
	require.NoError(t, err)

	env, err := ssh.New(t.Context(), target.host(),
		ssh.WithPort(target.port()),
		ssh.WithUser("tester"),
		ssh.WithPassword(testPassword),
		ssh.WithHostKeyCallback(xssh.FixedHostKey(target.hostKey)),
		ssh.WithJumpHost(jump.host(),
			ssh.WithPort(jump.port()),
			ssh.WithUser("tester"),
			ssh.WithSigners(jumpSigner),
			ssh.WithHostKeyCallback(xssh.FixedHostKey(jump.hostKey))),
	)
	require.NoError(t, err, "connecting through a jump host that takes a signer")

	t.Cleanup(func() { _ = env.Close() })

	runEcho(t, env)
	assert.Equal(t, []string{"publickey " + xssh.FingerprintSHA256(jumpPub)}, jump.authSeen(),
		"the jump host was logged into with the signer, not a password")
}

// TestBadSignersAreRefusedBeforeDialing pins that a nil signer, or a
// WithSigners call given none, is reported by New and names its hop, rather
// than being skipped in favour of another credential. Nothing listens, so
// these run without a server.
func TestBadSignersAreRefusedBeforeDialing(t *testing.T) {
	t.Parallel()

	priv, _ := newClientKey(t)

	good, err := xssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	cases := []struct {
		name string
		opts []ssh.Option
		want string
	}{
		{
			name: "no signers",
			opts: []ssh.Option{ssh.WithSigners()},
			want: `ssh: host "127.0.0.1": WithSigners was given no signers`,
		},
		{
			name: "a nil signer",
			opts: []ssh.Option{ssh.WithSigners(good, nil)},
			want: `ssh: host "127.0.0.1": signer 2 of 2 is nil`,
		},
		{
			name: "a nil signer on a jump host",
			opts: []ssh.Option{ssh.WithJumpHost("192.0.2.1",
				ssh.WithSigners(nil),
				ssh.WithInsecureIgnoreHostKey())},
			want: `ssh: jump host "192.0.2.1": signer 1 of 1 is nil`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// A password is configured too: the bad option must be refused,
			// not skipped in favour of it.
			opts := append([]ssh.Option{
				ssh.WithUser("tester"),
				ssh.WithPassword(testPassword),
				ssh.WithInsecureIgnoreHostKey(),
			}, tc.opts...)

			_, err := ssh.New(t.Context(), "127.0.0.1", opts...)
			require.EqualError(t, err, tc.want)
		})
	}
}
