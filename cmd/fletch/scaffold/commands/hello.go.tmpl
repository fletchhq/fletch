// Package commands holds the app's commands. fletch gen lists every
// exported func returning cli.Command in commands_gen.go.
package commands

import (
	"context"
	"flag"
	"fmt"

	"github.com/fletchhq/fletch/cli"
)

// Hello is an example command: fletch hello --name Ada.
func Hello() cli.Command {
	return cli.Command{
		Name:    "hello",
		Summary: "Print a greeting",
		Usage:   "hello [--name <name>]",
		Flags:   func(fs *flag.FlagSet) { fs.String("name", "world", "who to greet") },
		Run: func(ctx context.Context, c *cli.Context) error {
			_, err := fmt.Fprintf(c.Stdout, "Hello, %s!\n", c.String("name"))
			return err
		},
	}
}
