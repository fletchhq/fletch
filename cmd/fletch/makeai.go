package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// defaultAIModule is the module the AI generators write into without
// --module: the one fletch new --template agent makes.
const defaultAIModule = "assistant"

func (m *maker) aiModule() (string, error) {
	mod := m.modFlag
	if mod == "" {
		mod = defaultAIModule
	}
	return mod, moduleExists(mod)
}

func (m *maker) aiVars(mod, name string) []string {
	return []string{"{{pkg}}", mod, "{{name}}", name, "{{Name}}", pascal(name), "{{camel}}", camel(name), "{{slug}}", strings.ReplaceAll(name, "_", "-"), "{{ENV}}", strings.ToUpper(name) + "_MCP_TOKEN"}
}

// agent writes an agent constructor next to the module's other agents.
func (m *maker) agent(name string) error {
	mod, err := m.aiModule()
	if err != nil {
		return err
	}
	if err := m.write(filepath.Join("modules", mod, "agent_"+name+".go"), m.fill(agentTemplate, m.aiVars(mod, name)...)); err != nil {
		return err
	}
	m.hint("build it with New%sAgent(model, store, tools...) and pass it to converse.Agent or ailive.New", pascal(name))
	return nil
}

// tool writes a typed tool with its input and output.
func (m *maker) tool(name string) error {
	mod, err := m.aiModule()
	if err != nil {
		return err
	}
	if err := m.write(filepath.Join("modules", mod, "tool_"+name+".go"), m.fill(toolTemplate, m.aiVars(mod, name)...)); err != nil {
		return err
	}
	m.hint("add %sTool() to the tools of an agent, such as Tools in modules/%s/tools.go", pascal(name), mod)
	return nil
}

// eval writes an eval test of the module's agent behind the eval tag. It
// builds the agent with NewAgent and NewModel from config.AIConfig, as
// fletch new --template agent writes them.
func (m *maker) eval(name string) error {
	mod, err := m.aiModule()
	if err != nil {
		return err
	}
	agentGo, _ := os.ReadFile(filepath.Join("modules", mod, "agent.go"))
	aiGo, _ := os.ReadFile(filepath.Join("config", "ai.go"))
	if !strings.Contains(string(agentGo), "func NewAgent(") || !strings.Contains(string(agentGo), "func NewModel(") || !strings.Contains(string(aiGo), "type AIConfig struct") {
		return &makeError{Code: "no_agent", Message: fmt.Sprintf("modules/%s/agent.go has no NewAgent and NewModel, or config/ai.go no AIConfig", mod), Hint: "evals target the agent of fletch new --template agent; pass --module for another module"}
	}
	return m.write(filepath.Join("modules", mod, "evals", name+"_eval_test.go"), m.fill(evalTemplate, m.aiVars(mod, name)...))
}

// mcpServer writes a function that serves tools to MCP clients.
func (m *maker) mcpServer(name string) error {
	mod, err := m.aiModule()
	if err != nil {
		return err
	}
	vars := m.aiVars(mod, name)
	if err := m.write(filepath.Join("modules", mod, "mcp_"+name+".go"), m.fill(mcpServerTemplate, vars...)); err != nil {
		return err
	}
	m.hint("call mount%sMCP(a, tools...) in Register of modules/%s/module.go, and set %s", pascal(name), mod, strings.ToUpper(name)+"_MCP_TOKEN")
	return nil
}

const agentTemplate = `package {{pkg}}

import (
	"github.com/fletchhq/aikit"
	"github.com/fletchhq/aikit/agent"
)

const {{camel}}Instructions = ` + "`" + `You are the {{name}} agent. Answer briefly and plainly.` + "`" + `

// New{{Name}}Agent builds the {{name}} agent. It keeps its threads in store;
// tools that need approval wait for a person.
func New{{Name}}Agent(m aikit.Model, store agent.ThreadStore, tools ...aikit.Tool) (*agent.Agent, error) {
	return agent.New("{{name}}", m,
		agent.WithStore(store),
		agent.WithInstructions({{camel}}Instructions),
		agent.WithTools(tools...),
	)
}
`

const toolTemplate = `package {{pkg}}

import (
	"context"

	"github.com/fletchhq/aikit"
)

// {{Name}}Input is what the model sends to {{name}}. Its json tags name the
// fields, desc tags describe them, and validate tags bound them.
type {{Name}}Input struct {
	Query string ` + "`" + `json:"query" desc:"What to look up" validate:"min=1,max=200"` + "`" + `
}

// {{Name}}Output is what {{name}} returns to the model.
type {{Name}}Output struct {
	Result string ` + "`" + `json:"result"` + "`" + `
}

// {{Name}}Tool is the {{name}} tool. Add aikit.RequireApproval() when a call
// changes anything, and aikit.ReadOnly() when none does.
func {{Name}}Tool() aikit.Tool {
	return aikit.NewTool("{{name}}", "Describe what {{name}} does for the model.", func(ctx context.Context, in {{Name}}Input) ({{Name}}Output, error) {
		return {{Name}}Output{Result: in.Query}, nil
	}, aikit.ReadOnly())
}
`

const evalTemplate = `//go:build eval

package evals

import (
	"context"
	"testing"

	"github.com/fletchhq/aikit"
	"github.com/fletchhq/aikit/agent"
	"github.com/fletchhq/aikit/eval"

	"{{module}}/config"
	"{{module}}/modules/{{pkg}}"
)

// Test{{Name}}Evals asks the configured model, so it runs only with
// fletch test --evals.
func Test{{Name}}Evals(t *testing.T) {
	cfg, _, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.Provider == "" {
		t.Skip("no model in config/ai.yaml")
	}
	a, err := {{pkg}}.NewAgent(t.Context(), cfg.AI, agent.MemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	judge, err := {{pkg}}.NewModel(cfg.AI)
	if err != nil {
		t.Fatal(err)
	}
	answer := eval.Func(func(ctx context.Context, input string) (string, error) {
		res, err := a.Run(ctx, "", aikit.User(input))
		if err != nil {
			return "", err
		}
		return res.Response.Text(), nil
	})
	eval.Run(t, answer, eval.Cases{
		{Name: "{{name}}", Input: "Ask the agent something here.", Expect: eval.Rubric("Say what a good answer does.")},
	}, eval.Judge(judge))
}
`

const mcpServerTemplate = `package {{pkg}}

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"os"

	"github.com/fletchhq/aikit"
	"github.com/fletchhq/aikit/mcp"
	"github.com/fletchhq/fletch"
)

// mount{{Name}}MCP serves tools to MCP clients at /mcp/{{slug}}. Every request
// needs the bearer token in {{ENV}}; with none set the server is not
// mounted. A call that needs a person's approval is refused, since no one
// is there to give it: such tools stay in the app's own chat.
func mount{{Name}}MCP(a *fletch.App, tools ...aikit.Tool) {
	token := os.Getenv("{{ENV}}")
	if token == "" {
		slog.Warn("{{pkg}}: {{ENV}} is not set; /mcp/{{slug}} is off")
		return
	}
	handlers := make([]mcp.ToolHandler, len(tools))
	for i, t := range tools {
		handlers[i] = unattended{t}
	}
	srv := mcp.NewServer("{{name}}", "1.0.0",
		mcp.WithTools(handlers...),
		mcp.WithAuthenticator(func(ctx context.Context, got string) (context.Context, error) {
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				return nil, errors.New("invalid token")
			}
			return ctx, nil
		}),
	)
	a.Router().Mount("/mcp/{{slug}}", srv.Handler())
}

// unattended is a tool called with no person to approve it.
type unattended struct{ aikit.Tool }

func (t unattended) ReadOnly() bool {
	a, ok := t.Tool.(aikit.ToolAnnotated)
	return ok && a.ReadOnly()
}

func (t unattended) Destructive() bool {
	a, ok := t.Tool.(aikit.ToolAnnotated)
	return !ok || a.Destructive()
}

func (t unattended) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	if g, ok := t.Tool.(aikit.ToolApproval); ok && g.NeedsApproval(ctx, args) {
		return nil, errors.New("this call needs a person's approval; make it in the app's chat")
	}
	return t.Tool.Call(ctx, args)
}
`
