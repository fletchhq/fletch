package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

// axSync is `fletch ax sync [--agents=a,b]`: it writes the agent files.
// It inspects the app when it can, so the skills list the app's elements
// and presets; without an inspectable app they say how to list them
// instead. With ask (`fletch ax init`), a terminal user with no recorded
// agents is asked which to set up.
func axSync(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return axSyncWith(ctx, args, false, os.Stdin, stdout, stderr)
}

func axSyncWith(ctx context.Context, args []string, ask bool, stdin io.Reader, stdout, stderr io.Writer) int {
	name := "ax sync"
	if ask {
		name = "ax init"
	}
	fl := newFlags(name, stderr)
	agentList := fl.String("agents", "", "agents to write files for: "+strings.Join(ax.Agents, ","))
	if err := fl.Parse(args); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	in := ax.SyncInput{Version: fletch.Version, Docs: docsFS(ctx), Skills: skillsFS(ctx)}
	sources, listed := ecosystemSources(ctx)
	in.Sources, in.SourcesPartial = sources, !listed
	agentsSet := false
	fl.Visit(func(f *flag.Flag) { agentsSet = agentsSet || f.Name == "agents" })
	if agentsSet {
		agents, err := ax.ParseAgents(*agentList)
		if err != nil {
			fmt.Fprintf(stderr, "fletch %s: %v\n", name, err)
			return 2
		}
		in.Agents = agents
	} else if ask && stdinIsTerminal() {
		cfg, err := ax.LoadAXConfig(".")
		if err != nil {
			fmt.Fprintf(stderr, "fletch %s: %v\n", name, err)
			return 1
		}
		if len(cfg.Agents) == 0 {
			agents, err := askAgents(stdin, stdout)
			if err != nil {
				fmt.Fprintf(stderr, "fletch %s: %v\n", name, err)
				return 2
			}
			in.Agents = agents
		}
	}
	in.Module, _ = modulePath()
	switch app, err := loadApp(ctx, stderr); {
	case err != nil:
		fmt.Fprintf(stderr, "fletch %s: writing without app details: %v\n", name, err)
	case app.fromApp:
		in.Report = &app.report
	}
	res, err := ax.Sync(".", in)
	if err != nil {
		fmt.Fprintf(stderr, "fletch %s: %v\n", name, err)
		return 1
	}
	for _, f := range res.Wrote {
		fmt.Fprintln(stdout, "wrote", f)
	}
	for _, f := range res.Removed {
		fmt.Fprintln(stdout, "removed", f)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "fletch %s: %s\n", name, w)
	}
	return 0
}

// askAgents asks which agents to set up; an empty answer picks claude.
func askAgents(stdin io.Reader, stdout io.Writer) ([]string, error) {
	fmt.Fprintf(stdout, "Agents to set up (%s) [claude]: ", strings.Join(ax.Agents, ","))
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && line == "" {
		return []string{"claude"}, nil
	}
	if strings.TrimSpace(line) == "" {
		return []string{"claude"}, nil
	}
	return ax.ParseAgents(line)
}
