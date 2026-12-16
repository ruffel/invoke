package ssh_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/ssh"
	xssh "golang.org/x/crypto/ssh"
)

// Connect with a key file and check the host against known_hosts. There
// is no trust-on-first-use: a host that is not listed is refused.
func ExampleNew() { //nolint:testableexamples // Needs an SSH server, so it is compiled, not run.
	ctx := context.Background()
	home, _ := os.UserHomeDir()

	env, err := ssh.New(ctx, "build-3.example.net",
		ssh.WithUser("deploy"),
		ssh.WithPrivateKey(filepath.Join(home, ".ssh", "id_ed25519")),
		ssh.WithKnownHosts(filepath.Join(home, ".ssh", "known_hosts")),
	)
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()

	out, err := invoke.Text(ctx, env, invoke.New("uname", "-r"))
	if err != nil {
		panic(err)
	}

	fmt.Println(out)
}

// A key held in memory — from a secrets manager, an environment variable
// or a mounted secret — never needs writing to disk. Parse it, and pass
// the signer.
func ExampleWithSigners() { //nolint:testableexamples // Needs an SSH server, so it is compiled, not run.
	signer, err := xssh.ParsePrivateKey([]byte(os.Getenv("DEPLOY_KEY")))
	if err != nil {
		panic(err)
	}

	env, err := ssh.New(context.Background(), "build-3.example.net",
		ssh.WithUser("deploy"),
		ssh.WithSigners(signer),
		ssh.WithKnownHosts("/etc/ssh/ssh_known_hosts"),
	)
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()
}

// A host on a private network is reached through a jump host, as ssh -J
// does. Each hop has its own user, credentials and host-key check.
func ExampleWithJumpHost() { //nolint:testableexamples // Needs an SSH server, so it is compiled, not run.
	env, err := ssh.New(context.Background(), "10.0.17.11",
		ssh.WithUser("deploy"),
		ssh.WithAgent(),
		ssh.WithKnownHosts("/etc/ssh/ssh_known_hosts"),
		ssh.WithJumpHost("bastion.example.net",
			ssh.WithUser("jump"),
			ssh.WithAgent(),
			ssh.WithKnownHosts("/etc/ssh/ssh_known_hosts"),
		),
	)
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()
}
