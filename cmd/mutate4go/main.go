package main

import (
	"fmt"
	"os"

	"github.com/unclebob/mutate4go/internal/cli"
	"github.com/unclebob/mutate4go/internal/gocache"
	"github.com/unclebob/mutate4go/internal/runner"
)

func main() {
	// The runner points GOCACHEPROG back at this binary.
	if len(os.Args) == 4 && os.Args[1] == gocache.Arg {
		if err := gocache.Serve(os.Stdin, os.Stdout, os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, "mutate4go cache:", err)
			os.Exit(1)
		}
		return
	}
	err := runner.Run(cli.ValidateArgs(os.Args[1:]))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(runner.StatusCode(err))
	}
}
