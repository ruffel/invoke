package docker_test

import (
	"context"
	"fmt"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/docker"
)

// Run a command in a running container, named by name or ID. The daemon is
// found as the docker command finds it: WithHost, a named context,
// DOCKER_HOST, then the current context.
func ExampleNew() { //nolint:testableexamples // Needs a Docker daemon, so it is compiled, not run.
	ctx := context.Background()

	env, err := docker.New(ctx, "build-cache", docker.WithUser("app"))
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()

	out, err := invoke.Text(ctx, env, invoke.New("cat", "/etc/os-release"))
	if err != nil {
		panic(err)
	}

	fmt.Println(out)
}

// A daemon other than the ambient one is named by its context, as
// docker --context names it, or by its endpoint with WithHost. A relative
// remote path resolves against the container's working directory.
func ExampleWithContext() { //nolint:testableexamples // Needs a Docker daemon, so it is compiled, not run.
	ctx := context.Background()

	env, err := docker.New(ctx, "web", docker.WithContext("staging"))
	if err != nil {
		panic(err)
	}

	defer func() { _ = env.Close() }()

	if err := env.Upload(ctx, "./dist", "public"); err != nil {
		panic(err)
	}
}
