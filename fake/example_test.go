package fake_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
)

// Seed the files the code under test expects to find, run it, and read
// back what it left. The fake's own commands read and write the same
// filesystem.
func ExampleEnvironment_WriteFile() {
	env := fake.New()

	defer func() { _ = env.Close() }()

	if err := env.WriteFile("/etc/app/config.json", []byte(`{"port":8080}`), 0o644); err != nil {
		panic(err)
	}

	out, err := invoke.Text(context.Background(), env, invoke.New("cat", "/etc/app/config.json"))
	if err != nil {
		panic(err)
	}

	fmt.Println(out)

	content, err := fs.ReadFile(env.FS(), "etc/app/config.json")
	if err != nil {
		panic(err)
	}

	fmt.Println(len(content), "bytes")
	// Output:
	// {"port":8080}
	// 13 bytes
}

// A command the fake does not know fails as a missing one would on a real
// target, rather than inventing a result. Handle teaches it one.
func ExampleEnvironment_Handle() {
	env := fake.New()

	defer func() { _ = env.Close() }()

	_, err := invoke.Text(context.Background(), env, invoke.New("deploy", "--dry-run"))
	fmt.Println("before:", errors.Is(err, invoke.ErrNotFound))

	env.Handle("deploy", func(_ context.Context, cmd invoke.Command, s *fake.Session) int {
		_, _ = fmt.Fprintln(s.Stdout, "would deploy with", cmd.Args)

		return 0
	})

	out, err := invoke.Text(context.Background(), env, invoke.New("deploy", "--dry-run"))
	if err != nil {
		panic(err)
	}

	fmt.Println("after:", out)
	// Output:
	// before: true
	// after: would deploy with [--dry-run]
}

// A test can assert on what its code asked the target to run: Calls
// records every command started, in order, with its arguments as given.
func ExampleEnvironment_Calls() {
	env := fake.New()

	defer func() { _ = env.Close() }()

	env.Handle("systemctl", func(_ context.Context, cmd invoke.Command, s *fake.Session) int {
		_, _ = fmt.Fprintf(s.Stdout, "asked to %s\n", strings.Join(cmd.Args, " "))

		return 0
	})

	out, err := invoke.Text(context.Background(), env, invoke.New("systemctl", "restart", "nginx"))
	if err != nil {
		panic(err)
	}

	fmt.Println(out)

	for _, call := range env.Calls() {
		fmt.Println("recorded:", call.Path, call.Args)
	}
	// Output:
	// asked to restart nginx
	// recorded: systemctl [restart nginx]
}
