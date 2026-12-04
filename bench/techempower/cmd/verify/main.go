// Command verify checks a running server against the TFB requirements of
// each workload: status, headers, body shape, parameter clamping, HTML
// escaping and sort order, that /updates really wrote to the database, and
// that /cached-worlds serves the rows of cached_world.
// It exits 1 when any check fails.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/jackc/pgx/v5"
)

var failed bool

func main() {
	base := flag.String("url", "http://127.0.0.1:8080", "server base URL")
	only := flag.String("workloads", "plaintext,json,db,queries,updates,fortunes,cached", "comma-separated workloads to check")
	flag.Parse()
	checks := map[string]func(string){
		"plaintext": checkPlaintext,
		"json":      checkJSON,
		"db":        checkDB,
		"queries":   func(b string) { checkWorldList(b, "/queries?queries=") },
		"updates":   checkUpdates,
		"fortunes":  checkFortunes,
		"cached":    checkCached,
	}
	for name := range strings.SplitSeq(*only, ",") {
		fn, ok := checks[name]
		if !ok {
			fmt.Fprintf(os.Stderr, "verify: unknown workload %q\n", name)
			os.Exit(2)
		}
		before := failed
		failed = false
		fn(*base)
		if failed {
			fmt.Printf("FAIL %s\n", name)
		} else {
			fmt.Printf("PASS %s\n", name)
		}
		failed = failed || before
	}
	if failed {
		os.Exit(1)
	}
}

func errorf(format string, args ...any) {
	failed = true
	fmt.Printf("  - "+format+"\n", args...)
}

var client = &http.Client{Timeout: 10 * time.Second}

// get fetches url and checks the headers every TFB response needs.
func get(url, contentType string) []byte {
	res, err := client.Get(url)
	if err != nil {
		errorf("GET %s: %v", url, err)
		return nil
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		errorf("GET %s: read body: %v", url, err)
		return nil
	}
	if res.StatusCode != http.StatusOK {
		errorf("GET %s: status %d", url, res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != contentType && !strings.HasPrefix(ct, contentType+";") {
		errorf("GET %s: Content-Type %q, want %q", url, ct, contentType)
	}
	if res.Header.Get("Server") == "" {
		errorf("GET %s: no Server header", url)
	}
	if _, err := http.ParseTime(res.Header.Get("Date")); err != nil {
		errorf("GET %s: Date header %q: %v", url, res.Header.Get("Date"), err)
	}
	if res.ContentLength < 0 && !slices.Contains(res.TransferEncoding, "chunked") {
		errorf("GET %s: neither Content-Length nor chunked", url)
	}
	return body
}

func checkPlaintext(base string) {
	if b := get(base+"/plaintext", "text/plain"); string(b) != tfb.HelloWorld {
		errorf("/plaintext body %q", b)
	}
}

func checkJSON(base string) {
	var m map[string]any
	if err := json.Unmarshal(get(base+"/json", "application/json"), &m); err != nil {
		errorf("/json: %v", err)
		return
	}
	if len(m) != 1 || m["message"] != tfb.HelloWorld {
		errorf("/json body %v", m)
	}
}

func world(url string, raw json.RawMessage) (tfb.World, bool) {
	var m map[string]json.Number
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if err := d.Decode(&m); err != nil || len(m) != 2 {
		errorf("%s: world %s: want an object with exactly id and randomNumber", url, raw)
		return tfb.World{}, false
	}
	id, err1 := m["id"].Int64()
	rn, err2 := m["randomNumber"].Int64()
	if err1 != nil || err2 != nil || id < 1 || id > tfb.WorldRows || rn < 1 || rn > tfb.WorldRows {
		errorf("%s: world %s out of range", url, raw)
		return tfb.World{}, false
	}
	return tfb.World{ID: int32(id), RandomNumber: int32(rn)}, true
}

func checkDB(base string) {
	world(base+"/db", get(base+"/db", "application/json"))
}

// worldList fetches path+param and checks it is an array of n worlds.
func worldList(url string, n int) []tfb.World {
	var raw []json.RawMessage
	if err := json.Unmarshal(get(url, "application/json"), &raw); err != nil {
		errorf("%s: %v", url, err)
		return nil
	}
	if len(raw) != n {
		errorf("%s: %d worlds, want %d", url, len(raw), n)
	}
	var ws []tfb.World
	for _, r := range raw {
		if w, ok := world(url, r); ok {
			ws = append(ws, w)
		}
	}
	return ws
}

var counts = []struct {
	param string
	want  int
}{{"", 1}, {"foo", 1}, {"0", 1}, {"1", 1}, {"20", 20}, {"500", 500}, {"501", 500}}

func checkWorldList(base, path string) {
	for _, c := range counts {
		worldList(base+path+c.param, c.want)
	}
}

func checkUpdates(base string) {
	for _, c := range counts {
		worldList(base+"/updates?queries="+c.param, c.want)
	}
	seen := make(map[int32]bool, 500)
	for _, w := range worldList(base+"/updates?queries=500", 500) {
		if seen[w.RandomNumber] {
			errorf("/updates?queries=500: randomNumber %d given to two rows", w.RandomNumber)
			break
		}
		seen[w.RandomNumber] = true
	}
	matchTable("/updates", "world", worldList(base+"/updates?queries=20", 20))
}

func checkCached(base string) {
	checkWorldList(base, "/cached-worlds?count=")
	matchTable("/cached-worlds", "cached_world", worldList(base+"/cached-worlds?count=500", 500))
}

// matchTable checks that each of ws has the random number table holds for
// its id.
func matchTable(route, table string, ws []tfb.World) {
	dsn := os.Getenv("TFB_DSN")
	if dsn == "" {
		errorf("TFB_DSN is not set: cannot check %s against %s", route, table)
		return
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		errorf("connect: %v", err)
		return
	}
	defer conn.Close(ctx)
	for _, w := range ws {
		var rn int32
		if err := conn.QueryRow(ctx, "SELECT randomnumber FROM "+table+" WHERE id = $1", w.ID).Scan(&rn); err != nil {
			errorf("%s %d: %v", table, w.ID, err)
		} else if rn != w.RandomNumber {
			errorf("%s: %s %d: database has %d, response said %d", route, table, w.ID, rn, w.RandomNumber)
		}
	}
}

var fortuneRow = regexp.MustCompile(`<tr><td>(\d+)</td><td>(.*?)</td></tr>`)

func checkFortunes(base string) {
	body := string(get(base+"/fortunes", "text/html"))
	if !strings.HasPrefix(body, "<!DOCTYPE html><html><head><title>Fortunes</title></head><body><table><tr><th>id</th><th>message</th></tr>") {
		errorf("/fortunes: unexpected start %.120q", body)
	}
	if strings.Contains(body, "<script>") {
		errorf("/fortunes: <script> is not escaped")
	}
	want := append(slices.Clone(tfb.Fortunes), tfb.Fortune{ID: 0, Message: tfb.AdditionalFortune})
	tfb.SortFortunes(want)
	var got []tfb.Fortune
	for _, m := range fortuneRow.FindAllStringSubmatch(body, -1) {
		var id int32
		fmt.Sscan(m[1], &id)
		got = append(got, tfb.Fortune{ID: id, Message: html.UnescapeString(m[2])})
	}
	if !slices.Equal(got, want) {
		errorf("/fortunes rows:\n    got  %v\n    want %v", got, want)
	}
}
