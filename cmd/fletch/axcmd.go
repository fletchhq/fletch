package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

// axSync writes the agent files. It inspects the app when it can, so the
// skills list the app's elements and presets; without an inspectable app
// they say how to list them instead.
func axSync(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	in := ax.SyncInput{Version: fletch.Version, Docs: docsFS(ctx), Skills: skillsFS(ctx)}
	in.Module, _ = modulePath()
	switch app, err := loadApp(ctx, stderr); {
	case err != nil:
		fmt.Fprintln(stderr, "fletch ax sync: writing without app details:", err)
	case app.fromApp:
		in.Report = &app.report
	}
	res, err := ax.Sync(".", in)
	if err != nil {
		fmt.Fprintln(stderr, "fletch ax sync:", err)
		return 1
	}
	for _, f := range res.Wrote {
		fmt.Fprintln(stdout, "wrote", f)
	}
	for _, f := range res.Removed {
		fmt.Fprintln(stdout, "removed", f)
	}
	return 0
}

func mcpCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	env := toolEnv{stderr: stderr}
	srv := &ax.MCPServer{
		Name:    ax.MCPServerName,
		Version: fletch.Version,
		Tools:   ax.Tools(),
		Call: func(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
			return env.callTool(ctx, tool, args)
		},
	}
	if err := srv.Serve(ctx, stdin, stdout); err != nil {
		fmt.Fprintln(stderr, "fletch mcp:", err)
		return 1
	}
	return 0
}
