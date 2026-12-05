// Package github is the Converse connector for GitHub: an issue or pull
// request comment that mentions the bot starts a turn, and the answer is
// a comment on the same issue. Subscribe the webhook to "Issue comments"
// and "Issues". GitHub has no buttons, so approvals use /approve,
// /reject, and /edit comments.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/internal/api"
	"github.com/fletchhq/fletch/router/webhook"
)

// Platform is the connector's name.
const Platform = "github"

// DefaultAPIBase is GitHub's REST API.
const DefaultAPIBase = "https://api.github.com"

// Config configures the connector.
type Config struct {
	// WebhookSecret verifies X-Hub-Signature-256. Required.
	WebhookSecret string
	// Token is a GitHub App installation token or a fine-grained token
	// that may write issue comments. Required.
	Token string
	// BotLogin is the account the bot comments as, such as
	// "acme-assistant[bot]". Only comments that mention @BotLogin start a
	// turn, and the bot's own comments never do. Required.
	BotLogin string
	// APIBase overrides DefaultAPIBase, such as a GitHub Enterprise URL.
	APIBase    string
	HTTPClient *http.Client
}

// Connector is the GitHub connector.
type Connector struct {
	cfg     Config
	verify  *webhook.HMACVerifier
	mention *regexp.Regexp
}

// New returns a GitHub connector.
func New(cfg Config) *Connector {
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	cfg.APIBase = strings.TrimSuffix(cfg.APIBase, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	v := webhook.NewHMACVerifier(cfg.WebhookSecret, "X-Hub-Signature-256")
	v.Prefix = "sha256="
	login := strings.TrimSuffix(cfg.BotLogin, "[bot]")
	return &Connector{
		cfg:     cfg,
		verify:  v,
		mention: regexp.MustCompile(`(?i)(^|[^\w@/])@` + regexp.QuoteMeta(login) + `(?:\[bot\]|\b)`),
	}
}

// Name implements converse.Connector.
func (c *Connector) Name() string { return Platform }

type user struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type delivery struct {
	Action  string `json:"action"`
	Comment *struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User user   `json:"user"`
	} `json:"comment"`
	Issue struct {
		ID     int64  `json:"id"`
		Number int    `json:"number"`
		Body   string `json:"body"`
		User   user   `json:"user"`
	} `json:"issue"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// Webhook implements converse.Connector. It verifies X-Hub-Signature-256
// and queues new comments and issues that mention the bot.
func (c *Connector) Webhook(s converse.Sink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := webhook.ReadBody(w, r, webhook.DefaultMaxBody*25)
		if err != nil {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if c.cfg.WebhookSecret == "" || c.verify.Verify(r, body) != nil {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var d delivery
		if err := json.Unmarshal(body, &d); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		if in := c.incoming(r.Header.Get("X-GitHub-Event"), &d); in != nil {
			if err := s.Receive(r.Context(), in); err != nil {
				http.Error(w, "could not queue the event", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (c *Connector) self(u user) bool {
	return u.Type == "Bot" || strings.EqualFold(strings.TrimSuffix(u.Login, "[bot]"), strings.TrimSuffix(c.cfg.BotLogin, "[bot]"))
}

func (c *Connector) incoming(event string, d *delivery) *converse.Incoming {
	var id, ref, text string
	var from user
	switch {
	case event == "issue_comment" && d.Action == "created" && d.Comment != nil:
		id, ref, text, from = "comment:"+strconv.FormatInt(d.Comment.ID, 10), "c"+strconv.FormatInt(d.Comment.ID, 10), d.Comment.Body, d.Comment.User
	case event == "issues" && d.Action == "opened":
		id, ref, text, from = "issue:"+strconv.FormatInt(d.Issue.ID, 10), "i"+strconv.Itoa(d.Issue.Number), d.Issue.Body, d.Issue.User
	default:
		return nil
	}
	if c.cfg.BotLogin == "" || c.self(from) || !c.mention.MatchString(text) || d.Repository.FullName == "" {
		return nil
	}
	return &converse.Incoming{
		ID:   id,
		Ref:  converse.MessageRef{Address: converse.Address{Platform: Platform, Channel: d.Repository.FullName, Thread: strconv.Itoa(d.Issue.Number)}, ID: ref},
		User: from.Login,
		Text: strings.TrimSpace(c.mention.ReplaceAllString(text, "$1")),
	}
}

// repoPath is /repos/<owner>/<repo>, escaped.
func repoPath(fullName string) (string, error) {
	owner, repo, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || owner == ".." || repo == ".." || owner == "." || repo == "." {
		return "", fmt.Errorf("github: %q is not owner/repo", fullName)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo), nil
}

func (c *Connector) call(ctx context.Context, method, path string, body, out any) error {
	hdr := http.Header{
		"Authorization":        {"Bearer " + c.cfg.Token},
		"Accept":               {"application/vnd.github+json"},
		"X-Github-Api-Version": {"2022-11-28"},
	}
	return api.Call(ctx, c.cfg.HTTPClient, Platform, method, c.cfg.APIBase+path, hdr, body, out)
}

// Send implements converse.Connector: a comment on the issue or pull
// request.
func (c *Connector) Send(ctx context.Context, to converse.Address, out converse.Outgoing) (converse.MessageRef, error) {
	repo, err := repoPath(to.Channel)
	if err != nil {
		return converse.MessageRef{}, err
	}
	n, err := strconv.Atoi(to.Thread)
	if err != nil || n <= 0 {
		return converse.MessageRef{}, fmt.Errorf("github: %q is not an issue number", to.Thread)
	}
	var res struct {
		ID int64 `json:"id"`
	}
	if err := c.call(ctx, http.MethodPost, repo+"/issues/"+strconv.Itoa(n)+"/comments", map[string]string{"body": out.Text}, &res); err != nil {
		return converse.MessageRef{}, err
	}
	return converse.MessageRef{Address: to, ID: "c" + strconv.FormatInt(res.ID, 10)}, nil
}

// Edit implements converse.Editor for comments.
func (c *Connector) Edit(ctx context.Context, ref converse.MessageRef, out converse.Outgoing) error {
	repo, err := repoPath(ref.Channel)
	if err != nil {
		return err
	}
	id, ok := strings.CutPrefix(ref.ID, "c")
	if _, err := strconv.ParseInt(id, 10, 64); !ok || err != nil {
		return errors.New("github: only comments can be edited")
	}
	return c.call(ctx, http.MethodPatch, repo+"/issues/comments/"+id, map[string]string{"body": out.Text}, nil)
}

var reactions = map[converse.Reaction]string{converse.ReactSeen: "eyes", converse.ReactDone: "rocket", converse.ReactFailed: "confused"}

// React implements converse.Reactor on a comment or an issue.
func (c *Connector) React(ctx context.Context, ref converse.MessageRef, r converse.Reaction) error {
	content, ok := reactions[r]
	if !ok || len(ref.ID) < 2 {
		return nil
	}
	repo, err := repoPath(ref.Channel)
	if err != nil {
		return err
	}
	id := ref.ID[1:]
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return fmt.Errorf("github: bad message ID %q", ref.ID)
	}
	path := repo + "/issues/comments/" + id + "/reactions"
	if ref.ID[0] == 'i' {
		path = repo + "/issues/" + id + "/reactions"
	}
	return c.call(ctx, http.MethodPost, path, map[string]string{"content": content}, nil)
}
