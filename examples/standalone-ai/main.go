// Command standalone-ai serves an agent and its tools on a plain
// http.ServeMux, with no Fletch app: POST /chat runs a turn, and /mcp serves
// the same tools to MCP clients that send the bearer token in MCP_TOKEN.
//
// Any OpenAI-compatible endpoint works: set AI_BASE_URL, AI_MODEL, and
// AI_API_KEY.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/mcp"
	"github.com/fletchhq/fletch/ai/openai"
)

type timeIn struct {
	Zone string `json:"zone" desc:"An IANA time zone, such as Europe/Paris" validate:"min=1,max=64"`
}

type timeOut struct {
	Zone string `json:"zone"`
	Time string `json:"time"`
}

func tools(now func() time.Time) []ai.Tool {
	return []ai.Tool{
		ai.NewTool("current_time", "The current time in a time zone.", func(ctx context.Context, in timeIn) (timeOut, error) {
			loc, err := time.LoadLocation(in.Zone)
			if err != nil {
				return timeOut{}, err
			}
			return timeOut{Zone: in.Zone, Time: now().In(loc).Format(time.RFC3339)}, nil
		}, ai.ReadOnly()),
	}
}

type chatIn struct {
	Thread string `json:"thread"`
	Text   string `json:"text"`
}

type chatOut struct {
	Thread string `json:"thread"`
	Text   string `json:"text"`
}

func newMux(m ai.Model, mcpToken string, now func() time.Time) (*http.ServeMux, error) {
	ts := tools(now)
	a, err := agent.New("helper", m,
		agent.WithStore(agent.MemoryStore()),
		agent.WithInstructions("Answer briefly. Use current_time for the time anywhere."),
		agent.WithTools(ts...),
	)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat", func(w http.ResponseWriter, r *http.Request) {
		var in chatIn
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || in.Text == "" {
			http.Error(w, `send {"text": "..."}`, http.StatusBadRequest)
			return
		}
		res, err := a.Run(r.Context(), in.Thread, ai.User(in.Text))
		if err != nil {
			http.Error(w, "the agent failed", http.StatusBadGateway)
			return
		}
		thread := in.Thread
		if t, err := a.Store().Turn(r.Context(), res.Turn); err == nil {
			thread = t.ThreadID
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(chatOut{Thread: thread, Text: res.Response.Text()})
	})
	handlers := make([]mcp.ToolHandler, len(ts))
	for i, t := range ts {
		handlers[i] = t
	}
	srv := mcp.NewServer("standalone-ai", "0.1.0",
		mcp.WithTools(handlers...),
		mcp.WithAuthenticator(func(ctx context.Context, got string) (context.Context, error) {
			if mcpToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(mcpToken)) != 1 {
				return nil, errors.New("invalid token")
			}
			return ctx, nil
		}),
	)
	mux.Handle("/mcp", srv.Handler())
	return mux, nil
}

func main() {
	if os.Getenv("AI_MODEL") == "" {
		log.Fatal("set AI_MODEL, and AI_BASE_URL and AI_API_KEY for the endpoint")
	}
	m := openai.Compatible(os.Getenv("AI_BASE_URL"), os.Getenv("AI_API_KEY")).Model(os.Getenv("AI_MODEL"))
	mux, err := newMux(m, os.Getenv("MCP_TOKEN"), time.Now)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", mux))
}
