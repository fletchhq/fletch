// Command fletch is the Fletch CLI.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/elements/icon"
)

const usage = `usage:
  fletch ax inspect [--json]        subsystems, assets, images, and Crest elements
  fletch inspect routes [--json]    registered routes`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// newApp is the app the CLI inspects: the defaults plus the built-in elements.
func newApp() *fletch.App {
	return fletch.New(fletch.WithElements(icon.Element()))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fl := flag.NewFlagSet(args[0]+" "+args[1], flag.ContinueOnError)
	fl.SetOutput(stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(args[2:]); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	reg := newApp().Registry()
	switch args[0] + " " + args[1] {
	case "ax inspect":
		if *asJSON {
			return write(stdout, stderr, reg.InspectJSON)
		}
		printInspect(stdout, reg.Report())
		return 0
	case "inspect routes":
		if *asJSON {
			return write(stdout, stderr, reg.RoutesJSON)
		}
		for _, r := range reg.Routes() {
			fmt.Fprintf(stdout, "%-6s %s\n", r.Method, r.Pattern)
		}
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func write(stdout, stderr io.Writer, render func() ([]byte, error)) int {
	b, err := render()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	stdout.Write(b)
	return 0
}

func printInspect(w io.Writer, rep ax.InspectReport) {
	fmt.Fprintf(w, "fletch %s\n\nsubsystems:\n", rep.Fletch)
	names := make([]string, 0, len(rep.Subsystems))
	for name := range rep.Subsystems {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(w, "  %-9s %s\n", name, rep.Subsystems[name].Provider)
	}
	if rep.Assets != nil {
		fmt.Fprintf(w, "\nassets: %d manifest entries\n", rep.Assets.Manifest.Entries)
	}
	if rep.Images != nil {
		presets := make([]string, 0, len(rep.Images.Presets))
		for _, p := range rep.Images.Presets {
			presets = append(presets, p.Name)
		}
		fmt.Fprintf(w, "images: formats %s; presets %s\n", strings.Join(rep.Images.Formats, ", "), orNone(presets))
	}
	fmt.Fprintln(w, "\nelements:")
	for _, e := range rep.Elements {
		fmt.Fprintf(w, "  <%s> %s (%s)\n", e.Tag, e.Mode, e.Source)
	}
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
