package local_test

import (
	"context"
	"fmt"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/local"
)

// A command's working directory and environment are fields of the
// Command, so one value carries everything about what to run.
func ExampleNew() {
	env, err := local.New()
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()

	cmd := invoke.Command{
		Path: "sh",
		Args: []string{"-c", `echo "$GREETING from $(pwd)"`},
		Dir:  "/",
		Env:  []string{"GREETING=hello"},
	}

	out, err := invoke.Text(context.Background(), env, cmd)
	if err != nil {
		panic(err)
	}

	fmt.Println(out)
	// Output: hello from /
}
