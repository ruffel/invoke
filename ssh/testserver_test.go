package ssh_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// testServer is an in-process SSH server backed by the host's real shell.
// It exercises the provider's protocol handling — quoting, out-of-band
// env, exit-status and exit-signal extraction, signal delivery — against a
// genuine SSH conversation, without needing a container.
type testServer struct {
	addr      string
	hostKey   ssh.PublicKey
	config    *ssh.ServerConfig
	listener  net.Listener
	closeOnce sync.Once

	// loginShell runs each command line in place of /bin/sh, as the
	// login shell of the account does.
	loginShell string

	// rejectSFTP refuses the sftp subsystem, as a host with SFTP
	// disabled does.
	rejectSFTP bool

	// stallSFTP accepts the subsystem and then stops answering, as a
	// half-open connection does.
	stallSFTP bool

	// muteSFTP completes the version handshake and then stops answering,
	// so the client exists and a copy is under way when the server goes
	// quiet. muted closes when the first answer is dropped.
	muteSFTP  bool
	muted     chan struct{}
	mutedOnce sync.Once

	// extraHostKey is offered alongside the primary key, so a client
	// whose known_hosts records only one of them must ask for that one.
	extraHostKey ssh.Signer

	// refuseEnv declines every env request, as a stock sshd with no
	// AcceptEnv configuration does — the ordinary case in the field.
	refuseEnv bool

	// refusePTY declines pty-req, as a server with PermitTTY no does.
	refusePTY bool

	// unameOutput, when set, answers a uname probe with this text
	// instead of the host's own answer.
	unameOutput string

	// authorizedKey, when set, is accepted for public-key
	// authentication alongside the password.
	authorizedKey ssh.PublicKey

	// authMu guards authAttempts.
	authMu sync.Mutex

	// authAttempts records each credential the client presented, in the
	// order the server saw them: "password", or "publickey " followed by
	// the key's fingerprint. authSeen reads it.
	authAttempts []string

	// sabotageEnvFile deletes any delivery file a command line names
	// before running it, standing in for a tmp cleaner that got there
	// first.
	sabotageEnvFile bool

	// refuseEnvCommandExec declines the exec of a command carrying a
	// delivery-file prologue, so the file is written and its command
	// then never starts.
	refuseEnvCommandExec bool

	// failEnvWrites lets the write of a delivery file complete and then
	// reports it failed, as a write that ran out of room part way through
	// does: something is on disk, and the client was told it failed.
	failEnvWrites bool

	// loginEnv is added to the environment of every command the server
	// runs, as a login's own settings are, whether or not the client
	// asked for anything.
	loginEnv []string

	// noScratch answers the probe for a writable directory as a host
	// with none would.
	noScratch bool

	// blackholed, once set, stops the server answering global requests
	// while keeping every connection open — a link that silently died.
	blackholed atomic.Bool

	// silentChannels, once set, leaves every channel the client asks to
	// open unanswered, as a server that has stopped responding after
	// login does.
	silentChannels atomic.Bool

	// silentSessions, once set, opens sessions but answers no request
	// made on them.
	silentSessions atomic.Bool

	// holdCommands holds back the reply to each request to run a caller's
	// command, as distinct from the provider's own errands, until release
	// is closed. Then the command runs, or with neverRunHeld it is
	// answered and never run. heldEnded closes once a held command that
	// ran has ended.
	holdCommands bool
	neverRunHeld bool
	release      chan struct{}
	heldEnded    chan struct{}
	heldOnce     sync.Once
	held         atomic.Bool

	// refuseForwarding declines every direct-tcpip channel, as a server
	// with AllowTcpForwarding no does.
	refuseForwarding bool

	// dropSignals is how many signal requests are still to be refused
	// undelivered, as OpenSSH does when its killpg reaches a session whose
	// child has not yet made itself a process group.
	dropSignals atomic.Int32

	// signalsDropped counts the signal requests refused that way.
	signalsDropped atomic.Int32

	mu          sync.Mutex
	sessions    int
	forwards    int
	openConns   int
	keepAlives  int
	exitReports int
	execLines   []string
	conns       []net.Conn
}

// exitsReported is how many commands this server has sent an exit status
// for. A test that has to act after a command's status is on the wire
// waits on this rather than on a clock.
func (s *testServer) exitsReported() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.exitReports
}

func (s *testServer) noteExitReported() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.exitReports++
}

// sever drops every accepted connection, standing in for a link that
// dies without a close.
func (s *testServer) sever() {
	s.mu.Lock()
	conns := append([]net.Conn(nil), s.conns...)
	s.conns = nil
	s.mu.Unlock()

	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (s *testServer) trackConn(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.conns = append(s.conns, conn)
	s.openConns++
}

func (s *testServer) untrackConn() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.openConns--
}

// openConnections reports how many accepted connections are still open, so
// a chain that leaks its transport is visible rather than merely suspected.
func (s *testServer) openConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.openConns
}

// openForwards reports how many forwarded channels are currently open —
// the jump-host equivalent of openSessions.
func (s *testServer) openForwards() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.forwards
}

func (s *testServer) forwardOpened() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.forwards++
}

func (s *testServer) forwardClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.forwards--
}

// recordExec notes a command line the server was asked to run, so tests
// can assert on what actually crossed the wire.
func (s *testServer) recordExec(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.execLines = append(s.execLines, line)
}

// execLine returns the command lines the server has been asked to run.
func (s *testServer) recordedExecs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.execLines...)
}

// probesRun counts the probes for a writable directory the server has
// been asked to run.
func (s *testServer) probesRun() int {
	n := 0

	for _, line := range s.recordedExecs() {
		if strings.Contains(line, scratchProbeEntry) {
			n++
		}
	}

	return n
}

// serverOption configures a test server before it starts listening.
type serverOption func(*testServer)

// withoutSFTP builds a server that refuses the sftp subsystem.
func withoutSFTP() serverOption {
	return func(s *testServer) { s.rejectSFTP = true }
}

// withLoginShell has the server run command lines with shell, as an
// account whose login shell it is does.
func withLoginShell(shell string) serverOption {
	return func(s *testServer) { s.loginShell = shell }
}

// withStalledSFTP builds a server whose sftp subsystem never answers.
func withStalledSFTP() serverOption {
	return func(s *testServer) { s.stallSFTP = true }
}

// withMutedSFTP builds a server whose sftp subsystem answers the version
// handshake and nothing after it.
func withMutedSFTP() serverOption {
	return func(s *testServer) {
		s.muteSFTP = true
		s.muted = make(chan struct{})
	}
}

// withExtraHostKey offers a second host key of a different type, which
// the client will prefer unless it constrains negotiation.
// withAuthorizedKey accepts the given public key for authentication,
// alongside the password.
func withAuthorizedKey(pub ssh.PublicKey) serverOption {
	return func(s *testServer) { s.authorizedKey = pub }
}

// withRefusedPTY declines pty-req, as a server with PermitTTY no does.
func withRefusedPTY() serverOption {
	return func(s *testServer) { s.refusePTY = true }
}

// withUnameOutput answers a uname probe with the given text, standing
// in for a server whose operating system this package has never met.
func withUnameOutput(out string) serverOption {
	return func(s *testServer) { s.unameOutput = out }
}

// withRefusedEnv declines every env request, which is what a stock sshd
// does: AcceptEnv names nothing by default.
func withRefusedEnv() serverOption {
	return func(s *testServer) { s.refuseEnv = true }
}

// withSabotagedEnvFile deletes a delivery file named by a command line
// just before the command runs.
func withSabotagedEnvFile() serverOption {
	return func(s *testServer) { s.sabotageEnvFile = true }
}

// withRefusedEnvCommandExec declines the exec of any command carrying a
// delivery-file prologue.
func withRefusedEnvCommandExec() serverOption {
	return func(s *testServer) { s.refuseEnvCommandExec = true }
}

// withFailedEnvWrites reports every write of a delivery file as failed,
// after letting it write.
func withFailedEnvWrites() serverOption {
	return func(s *testServer) { s.failEnvWrites = true }
}

// withLoginEnv sets KEY=VALUE pairs in every command's environment, as a
// login's own settings would, such as a TMPDIR of its own.
func withLoginEnv(pairs ...string) serverOption {
	return func(s *testServer) { s.loginEnv = append(s.loginEnv, pairs...) }
}

// withNoScratch answers the probe for a writable directory as a host on
// which every candidate is read-only would.
func withNoScratch() serverOption {
	return func(s *testServer) { s.noScratch = true }
}

func withExtraHostKey(signer ssh.Signer) serverOption {
	return func(s *testServer) { s.extraHostKey = signer }
}

// withRefusedForwarding declines every direct-tcpip channel, as a jump host
// with AllowTcpForwarding no does.
func withRefusedForwarding() serverOption {
	return func(s *testServer) { s.refuseForwarding = true }
}

// withDroppedSignals refuses the first n signal requests without
// delivering them, as OpenSSH does to a kill that lands between the
// session's fork and its child's setsid.
func withDroppedSignals(n int32) serverOption {
	return func(s *testServer) { s.dropSignals.Store(n) }
}

// blackholeNow makes the server stop answering global requests while
// keeping every connection open, as a silently dead link does.
func (s *testServer) blackholeNow() {
	s.blackholed.Store(true)
}

// silenceNow stops the server answering requests to open a channel, while
// keeping every connection open.
func (s *testServer) silenceNow() {
	s.silentChannels.Store(true)
}

// withSilenceAfterLogin builds a server that completes the handshake and
// authentication and then answers no request to open a channel.
func withSilenceAfterLogin() serverOption {
	return func(s *testServer) { s.silentChannels.Store(true) }
}

// withHeldCommands builds a server that holds back its reply to a request
// to run a caller's command until release is closed, then runs it.
func withHeldCommands() serverOption {
	return func(s *testServer) {
		s.holdCommands = true
		s.release = make(chan struct{})
		s.heldEnded = make(chan struct{})
	}
}

// commandHeld reports whether a request to run a command is being held.
func (s *testServer) commandHeld() bool {
	return s.held.Load()
}

// withHeldCommandsNeverRun is withHeldCommands, except that the command is
// answered once released and never run.
func withHeldCommandsNeverRun() serverOption {
	return func(s *testServer) {
		withHeldCommands()(s)
		s.neverRunHeld = true
	}
}

// withSilentSessions builds a server that opens sessions and then answers
// nothing asked of them.
func withSilentSessions() serverOption {
	return func(s *testServer) { s.silentSessions.Store(true) }
}

// keepAliveCount reports how many keepalive probes the server answered.
func (s *testServer) keepAliveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.keepAlives
}

// handleGlobalRequests answers connection-level requests, counting
// keepalive probes.
func (s *testServer) handleGlobalRequests(reqs <-chan *ssh.Request) {
	for req := range reqs {
		if s.blackholed.Load() {
			continue // Swallowed: no reply ever comes.
		}

		if req.Type == "keepalive@openssh.com" {
			s.mu.Lock()
			s.keepAlives++
			s.mu.Unlock()
		}

		reply(req, false)
	}
}

// openSessions reports how many session channels are currently open, so
// leaks are observable.
func (s *testServer) openSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sessions
}

// recordAuth notes one credential the client presented.
func (s *testServer) recordAuth(attempt string) {
	s.authMu.Lock()
	defer s.authMu.Unlock()

	s.authAttempts = append(s.authAttempts, attempt)
}

// authSeen returns every credential presented so far, in order.
func (s *testServer) authSeen() []string {
	s.authMu.Lock()
	defer s.authMu.Unlock()

	return append([]string(nil), s.authAttempts...)
}

func (s *testServer) sessionOpened() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessions++
}

func (s *testServer) sessionClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessions--
}

const testPassword = "correct-horse"

// startTestServer launches a server on a random localhost port and stops it
// when the test finishes.
func startTestServer(t *testing.T, opts ...serverOption) *testServer {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "host key")

	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err, "host signer")

	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // Test listener.
	require.NoError(t, err, "listen")

	srv := &testServer{
		addr:     listener.Addr().String(),
		hostKey:  signer.PublicKey(),
		listener: listener,
	}

	for _, opt := range opts {
		opt(srv)
	}

	config := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			srv.recordAuth("password")

			if string(password) == testPassword {
				return &ssh.Permissions{}, nil
			}

			return nil, errors.New("invalid password")
		},
	}
	config.AddHostKey(signer)

	if srv.extraHostKey != nil {
		config.AddHostKey(srv.extraHostKey)
	}

	if srv.authorizedKey != nil {
		config.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			srv.recordAuth("publickey " + ssh.FingerprintSHA256(key))

			if bytes.Equal(key.Marshal(), srv.authorizedKey.Marshal()) {
				return &ssh.Permissions{}, nil
			}

			return nil, errors.New("unknown public key")
		}
	}

	srv.config = config

	go srv.acceptLoop()

	t.Cleanup(srv.close)

	return srv
}

func (s *testServer) close() {
	s.closeOnce.Do(func() { _ = s.listener.Close() })
}

func (s *testServer) host() string {
	host, _, _ := net.SplitHostPort(s.addr)

	return host
}

func (s *testServer) port() int {
	_, portStr, _ := net.SplitHostPort(s.addr)
	port, _ := strconv.Atoi(portStr)

	return port
}

func (s *testServer) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return // Listener closed.
		}

		go s.handleConn(conn)
	}
}

func (s *testServer) handleConn(conn net.Conn) {
	s.trackConn(conn)

	defer s.untrackConn()

	sshConn, chans, reqs, err := ssh.NewServerConn(conn, s.config)
	if err != nil {
		_ = conn.Close()

		return
	}

	defer func() { _ = sshConn.Close() }()

	go s.handleGlobalRequests(reqs)

	for newChannel := range chans {
		if s.silentChannels.Load() {
			continue // Never accepted, never refused.
		}

		switch newChannel.ChannelType() {
		case "session":
			channel, requests, err := newChannel.Accept()
			if err != nil {
				continue
			}

			s.sessionOpened()

			go func() {
				defer s.sessionClosed()

				s.serveSession(channel, requests)
			}()
		case "direct-tcpip":
			go s.handleForward(newChannel)
		default:
			_ = newChannel.Reject(ssh.UnknownChannelType, "unsupported channel type")
		}
	}
}

// directTCPIP is the payload a client sends to open a forwarded
// connection, as RFC 4254 section 7.2 defines it. The x/crypto server side
// exports no type for it, so this mirrors the wire format.
type directTCPIP struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

// handleForward answers a direct-tcpip channel — the request a client makes
// of a jump host — by connecting to the address it names and splicing the
// two together.
func (s *testServer) handleForward(newChannel ssh.NewChannel) {
	if s.refuseForwarding {
		// What a server with AllowTcpForwarding no answers, which is a
		// refusal on policy grounds rather than a failure to connect.
		_ = newChannel.Reject(ssh.Prohibited, "administratively prohibited")

		return
	}

	var payload directTCPIP
	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")

		return
	}

	addr := net.JoinHostPort(payload.DestAddr, strconv.Itoa(int(payload.DestPort)))

	target, err := net.Dial("tcp", addr) //nolint:noctx // Test forward; lifetime is the channel.
	if err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, err.Error())

		return
	}

	channel, requests, err := newChannel.Accept()
	if err != nil {
		_ = target.Close()

		return
	}

	s.forwardOpened()

	defer func() {
		_ = target.Close()
		_ = channel.Close()

		s.forwardClosed()
	}()

	go ssh.DiscardRequests(requests)

	done := make(chan struct{}, 2)

	go func() { _, _ = io.Copy(channel, target); done <- struct{}{} }()
	go func() { _, _ = io.Copy(target, channel); done <- struct{}{} }()

	<-done
}

// sessionState carries the per-session environment and the running command,
// so a signal request can reach the process. A signal that arrives before
// the command has started (the client can signal immediately after the exec
// request) is buffered and applied once it does.
type sessionState struct {
	env []string

	// pty records a terminal request, which the command is then given a
	// real one for: without it "is this a terminal" answers no and the
	// contract would pass against a server that ignored the request.
	pty bool

	mu      sync.Mutex
	cmd     *exec.Cmd
	pending os.Signal
}

func (s *sessionState) setCmd(cmd *exec.Cmd) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cmd = cmd
	if s.pending != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(s.pending)
		s.pending = nil
	}
}

// serveSession handles a session the way the server's options say to.
func (s *testServer) serveSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	if s.silentSessions.Load() {
		for range requests { //nolint:revive // Drained unanswered: no reply ever comes.
		}

		return
	}

	if s.holdCommands {
		requests = s.holdingCommands(requests)
	}

	s.handleSession(channel, requests)
}

// holdingCommands passes requests through, except that a request to run a
// caller's command is held until release is closed. The provider's own
// errands — probes, checks, writing and removing files — never exec a
// quoted command, and a caller's command always does.
func (s *testServer) holdingCommands(requests <-chan *ssh.Request) <-chan *ssh.Request {
	out := make(chan *ssh.Request)

	var held sync.WaitGroup

	go func() {
		defer func() {
			held.Wait()
			close(out)
		}()

		for req := range requests {
			if req.Type != "exec" || !strings.Contains(execCommand(req.Payload), "exec '") {
				out <- req

				continue
			}

			s.held.Store(true)

			held.Go(func() {
				<-s.release

				if s.neverRunHeld {
					reply(req, true)

					return
				}

				out <- req
			})
		}
	}()

	return out
}

func (s *testServer) handleSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	state := &sessionState{}

	for req := range requests {
		switch req.Type {
		case "env":
			if s.refuseEnv {
				reply(req, false)

				continue
			}

			state.addEnv(req.Payload)
			reply(req, true)
		case "exec":
			line := execCommand(req.Payload)
			s.recordExec(line)

			// Only the command-carrying exec is refused: its prologue
			// starts with the readability guard. The write and any
			// cleanup pass, so the orphan is the fix's to remove.
			if s.refuseEnvCommandExec && namesEnvFile(line) && strings.Contains(line, "[ -r ") {
				reply(req, false)

				continue
			}

			if s.sabotageEnvFile {
				removeEnvFilesNamedIn(line)
			}

			line = s.stagedLine(line)

			// The reply must go out before the command starts. A command can
			// finish and close the channel in single-digit milliseconds, and a
			// closed channel silently drops the reply — the client's pending
			// exec request then fails with EOF, reporting a transport failure
			// on a connection that never failed. A real sshd answers the
			// request before it runs the command, so the ordering is also
			// what this server exists to imitate.
			reply(req, true)

			go s.runExec(channel, state, line)
		case "pty-req":
			if s.refusePTY {
				reply(req, false)

				continue
			}

			state.pty = true

			reply(req, true)
		case "signal":
			s.handleSignal(state, req)
		case "subsystem":
			s.startSubsystem(channel, req)
		default:
			// pty-req, shell, and the rest are unsupported.
			reply(req, false)
		}
	}
}

// handleSignal delivers a signal request to the session's command, unless
// the server is still dropping them.
//
// The reply goes before the signal, as it does from sshd, which answers
// the request before it reaps the child. Signaling first let a command
// the signal killed report its exit and close the channel ahead of the
// reply, and the client's request then failed with EOF.
func (s *testServer) handleSignal(state *sessionState, req *ssh.Request) {
	if s.dropSignals.Add(-1) >= 0 {
		s.signalsDropped.Add(1)
		reply(req, false)

		return
	}

	reply(req, true)
	state.forwardSignal(signalName(req.Payload))
}

// startSubsystem answers a subsystem request according to the server's
// configured SFTP behavior.
func (s *testServer) startSubsystem(channel ssh.Channel, req *ssh.Request) {
	if subsystemName(req.Payload) != "sftp" || s.rejectSFTP {
		reply(req, false)

		return
	}

	reply(req, true)

	// A stalled server accepts the subsystem and then never answers,
	// leaving the client blocked on a round trip.
	if s.stallSFTP {
		return
	}

	if s.muteSFTP {
		go serveSFTP(&mutedChannel{Channel: channel, onMute: func() { s.mutedOnce.Do(func() { close(s.muted) }) }})

		return
	}

	go serveSFTP(channel)
}

// mutedChannel delivers the first answer written to it and silently drops
// the rest. The first is the version reply, so the client finishes its
// handshake and then waits on answers that never come, while the server
// goes on reading.
type mutedChannel struct {
	ssh.Channel

	// onMute reports the first answer dropped: the client has finished
	// its handshake and is waiting on a request.
	onMute func()

	mu       sync.Mutex
	answered bool
}

func (c *mutedChannel) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.answered {
		c.onMute()

		return len(p), nil
	}

	c.answered = true

	return c.Channel.Write(p)
}

// Close and CloseWrite do nothing: a server that has gone quiet does not
// answer the end of its input either.
func (c *mutedChannel) Close() error      { return nil }
func (c *mutedChannel) CloseWrite() error { return nil }

func (s *sessionState) addEnv(payload []byte) {
	name, rest := readString(payload)
	value, _ := readString(rest)
	s.env = append(s.env, name+"="+value)
}

func (s *sessionState) forwardSignal(name string) {
	sig, ok := signalToSyscall(name)
	if !ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(sig)

		return
	}

	// The command has not started yet; apply the signal when it does.
	s.pending = sig
}

// runExec runs the requested command through the host shell, wiring the
// channel to its streams, then reports the exit status or signal.
// stagedLine is the command line the server runs in place of line, for a
// test that stages a particular answer.
func (s *testServer) stagedLine(line string) string {
	switch {
	case s.unameOutput != "" && strings.Contains(line, "uname"):
		// The probe runs a real command either way; only the answer is
		// staged.
		return "echo " + s.unameOutput

	case s.failEnvWrites && strings.Contains(line, "cat > '") && namesEnvFile(line):
		return line + "; exit 1"

	case s.noScratch && strings.Contains(line, scratchProbeEntry):
		return "exit 1"

	default:
		return line
	}
}

func (s *testServer) runExec(channel ssh.Channel, state *sessionState, command string) {
	if s.holdCommands && strings.Contains(command, "exec '") {
		defer s.heldOnce.Do(func() { close(s.heldEnded) })
	}

	shell := "/bin/sh"
	if s.loginShell != "" {
		shell = s.loginShell
	}

	cmd := exec.Command(shell, "-c", command) //nolint:noctx // Test server runs the requested command; lifetime is the session.

	cmd.Env = append(append(os.Environ(), s.loginEnv...), state.env...)

	if state.pty {
		s.runExecWithPTY(channel, state, cmd)

		return
	}

	cmd.Stdout = channel
	cmd.Stderr = channel.Stderr()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		exitWith(channel, 1)

		return
	}

	if err := cmd.Start(); err != nil {
		exitWith(channel, 127)

		return
	}

	state.setCmd(cmd)

	go func() {
		_, _ = io.Copy(stdin, channel)
		_ = stdin.Close()
	}()

	s.reportExit(channel, cmd.Wait())
}

// ptyDrainGrace bounds the wait for a terminal's output to reach the
// channel after the command has exited, so a descendant still holding the
// terminal open cannot stall the session for good.
const ptyDrainGrace = 2 * time.Second

// runExecWithPTY runs the command attached to a real pseudo-terminal, so
// a command asking whether it has one gets a truthful answer.
func (s *testServer) runExecWithPTY(channel ssh.Channel, state *sessionState, cmd *exec.Cmd) {
	master, err := pty.Start(cmd)
	if err != nil {
		exitWith(channel, 1)

		return
	}

	defer func() { _ = master.Close() }()

	state.setCmd(cmd)

	go func() { _, _ = io.Copy(master, channel) }()

	drained := make(chan struct{})

	go func() {
		defer close(drained)

		_, _ = io.Copy(channel, master)
	}()

	waitErr := cmd.Wait()

	// The terminal's output has to arrive before the exit status closes
	// the channel, or the command's last words are thrown away — which a
	// real server does not do. Reading the terminal ends when the command
	// releases it, which exiting does.
	select {
	case <-drained:
	case <-time.After(ptyDrainGrace):
	}

	s.reportExit(channel, waitErr)
}

// reportExit sends the SSH exit-status or exit-signal for a finished
// command, mirroring what a real sshd does.
func (s *testServer) reportExit(channel ssh.Channel, waitErr error) {
	defer func() { _ = channel.Close() }()

	// Recorded after the status is written, so a test waiting on this
	// knows the status is on the wire and not merely decided.
	defer s.noteExitReported()

	if waitErr == nil {
		exitWith(channel, 0)

		return
	}

	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		exitWith(channel, 1)

		return
	}

	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if ok && status.Signaled() {
		exitBySignal(channel, sysToSignalName(status.Signal()))

		return
	}

	exitWith(channel, exitErr.ExitCode())
}

func exitWith(channel ssh.Channel, code int) {
	payload := struct{ Status uint32 }{Status: uint32(code)} //nolint:gosec // Exit codes are small non-negative values.
	_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(&payload))
}

func exitBySignal(channel ssh.Channel, name string) {
	payload := struct {
		Signal     string
		CoreDumped bool
		Error      string
		Lang       string
	}{Signal: name}
	_, _ = channel.SendRequest("exit-signal", false, ssh.Marshal(&payload))
}

func reply(req *ssh.Request, ok bool) {
	if req.WantReply {
		_ = req.Reply(ok, nil)
	}
}

// execCommand extracts the command string from an exec request payload.
func execCommand(payload []byte) string {
	cmd, _ := readString(payload)

	return cmd
}

// signalName extracts the signal name from a signal request payload.
func signalName(payload []byte) string {
	name, _ := readString(payload)

	return name
}

// subsystemName extracts the name from a subsystem request payload.
func subsystemName(payload []byte) string {
	name, _ := readString(payload)

	return name
}

// serveSFTP serves the SFTP subsystem for one session, backed by the
// host's real filesystem — the same one the exec-backed probes inspect.
func serveSFTP(channel ssh.Channel) {
	server, err := sftp.NewServer(channel)
	if err != nil {
		_ = channel.Close()

		return
	}

	_ = server.Serve()
	_ = server.Close()
	_ = channel.Close()
}

// readString reads an SSH wire string (uint32 length prefix) from b.
func readString(b []byte) (string, []byte) {
	if len(b) < 4 {
		return "", nil
	}

	n := binary.BigEndian.Uint32(b)
	if int(n) > len(b)-4 {
		return "", nil
	}

	return string(b[4 : 4+n]), b[4+n:]
}

// scratchProbeEntry is in the name of the entry the probe for a writable
// directory creates, and so in its command line.
const scratchProbeEntry = "/.invoke-probe-"

// envFileName matches the name of a delivery file, without its directory.
var envFileName = regexp.MustCompile(`^\.invoke-env-[A-Za-z0-9]+$`)

// envFilesNamedIn returns the delivery files a command line names, in
// whichever directory the probe chose. The paths are read back out of
// their quoting, so a directory with spaces or quotes in its name comes
// back whole.
func envFilesNamedIn(line string) []string {
	var files []string

	for _, word := range quotedWords(line) {
		if strings.HasPrefix(word, "/") && envFileName.MatchString(path.Base(word)) {
			files = append(files, word)
		}
	}

	return files
}

// namesEnvFile reports whether a command line names a delivery file.
func namesEnvFile(line string) bool {
	return len(envFilesNamedIn(line)) > 0
}

// quotedWords decodes every argument a command line carries in the form
// quoteArg gives it: single-quoted runs, joined by \' for each quote the
// argument holds.
func quotedWords(line string) []string {
	var words []string

	for i := 0; i < len(line); {
		if line[i] != '\'' {
			i++

			continue
		}

		var word strings.Builder

		for i < len(line) && line[i] == '\'' {
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return words
			}

			word.WriteString(line[i+1 : i+1+end])
			i += end + 2

			if !strings.HasPrefix(line[i:], `\'`) {
				break
			}

			word.WriteByte('\'')

			i += 2
		}

		words = append(words, word.String())
	}

	return words
}

// removeEnvFilesNamedIn deletes every delivery file a command line
// names, standing in for a tmp cleaner racing the shell.
func removeEnvFilesNamedIn(line string) {
	for _, path := range envFilesNamedIn(line) {
		_ = os.Remove(path)
	}
}
