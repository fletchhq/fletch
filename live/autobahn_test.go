package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAutobahn runs the crossbario/autobahn-testsuite fuzzing client in
// Docker against an echo server built on Live's own upgrade and read path.
// It needs Docker, so it runs only with FLETCH_AUTOBAHN=1:
//
//	FLETCH_AUTOBAHN=1 go test -run TestAutobahn -timeout 30m ./live
//
// On Linux the container uses host networking; elsewhere it reaches the
// host as host.docker.internal. Set FLETCH_AUTOBAHN_REPORTS to keep the
// report directory.
func TestAutobahn(t *testing.T) {
	if os.Getenv("FLETCH_AUTOBAHN") != "1" {
		t.Skip("set FLETCH_AUTOBAHN=1 to run the Autobahn suite in Docker")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(autobahnEcho)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	host, network := "host.docker.internal", []string{}
	if runtime.GOOS == "linux" {
		host, network = "127.0.0.1", []string{"--network", "host", "--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())}
	}
	tmpl, err := os.ReadFile(filepath.Join("testdata", "autobahn", "fuzzingclient.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	cfg := strings.ReplaceAll(string(tmpl), "SERVER_ADDR", host+":"+port)
	if err := os.WriteFile(filepath.Join(cfgDir, "fuzzingclient.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	reports := os.Getenv("FLETCH_AUTOBAHN_REPORTS")
	if reports == "" {
		reports = t.TempDir()
	}
	if reports, err = filepath.Abs(reports); err != nil {
		t.Fatal(err)
	}
	name := "fletch-autobahn-" + strconv.Itoa(os.Getpid())
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	args := append([]string{"run", "--rm", "--name", name}, network...)
	args = append(args, "-v", cfgDir+":/config:ro", "-v", reports+":/reports",
		"crossbario/autobahn-testsuite", "wstest", "-m", "fuzzingclient", "-s", "/config/fuzzingclient.json")
	cmd := exec.Command("docker", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	raw, err := os.ReadFile(filepath.Join(reports, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]map[string]struct {
		Behavior      string `json:"behavior"`
		BehaviorClose string `json:"behaviorClose"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	cases := index["fletch-live"]
	if len(cases) == 0 {
		t.Fatalf("index.json has no fletch-live results: %.300s", raw)
	}
	counts := map[string]int{}
	var failed []string
	for id, c := range cases {
		counts[c.Behavior]++
		if c.Behavior != "FAILED" && c.BehaviorClose != "FAILED" {
			continue
		}
		if why, ok := upstreamFailures[id]; ok {
			t.Logf("autobahn: %s %s/%s, known upstream: %s", id, c.Behavior, c.BehaviorClose, why)
			continue
		}
		failed = append(failed, fmt.Sprintf("%s (%s/%s)", id, c.Behavior, c.BehaviorClose))
	}
	var keys []string
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var summary []string
	for _, k := range keys {
		summary = append(summary, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	slices.Sort(failed)
	t.Logf("autobahn: %d cases: %s", len(cases), strings.Join(summary, " "))
	if len(failed) > 0 {
		t.Fatalf("autobahn: %d failed: %s", len(failed), strings.Join(failed, ", "))
	}
}

// upstreamFailures are cases the websocket library decides before Live sees
// a frame. Any other FAILED case fails the test.
var upstreamFailures = map[string]string{
	"7.5.1": "coder/websocket answers a close frame whose reason is invalid UTF-8 with the peer's own code instead of 1002/1007; it writes that reply inside Read, and excludes the case from its own Autobahn run",
}

// autobahnEcho echoes every message through acceptSocket and readMessage,
// the calls serveSocket makes. The suite's 9.x cases send messages up to
// 16 MiB, so the echo raises the read limit; Live keeps wsReadLimit.
func autobahnEcho(w http.ResponseWriter, r *http.Request) {
	c, err := acceptSocket(w, r, []string{"*"})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 20)
	for {
		typ, b, err := readMessage(r.Context(), c)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		err = c.Write(ctx, typ, b)
		cancel()
		if err != nil {
			return
		}
	}
}
