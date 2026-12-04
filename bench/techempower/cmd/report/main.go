// Command report turns the raw.jsonl that run.sh writes into results.md
// and results.json: for each server and workload the round with the median
// req/s (its p50 and p99 with it), the spread over rounds, and Fletch's
// throughput as a percentage of each other server.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type loadResult struct {
	RPS        float64 `json:"rps"`
	P50us      float64 `json:"p50_us"`
	P99us      float64 `json:"p99_us"`
	Requests   int64   `json:"requests"`
	Errors     int64   `json:"errors"`
	Non200     int64   `json:"non_200"`
	BadBody    int64   `json:"bad_body"`
	LoadgenCPU float64 `json:"loadgen_cpu_util"`
}

type line struct {
	Round    int        `json:"round"`
	Server   string     `json:"server"`
	Workload string     `json:"workload"`
	Result   loadResult `json:"result"`
}

const subject = "fletch"

func main() {
	dir := flag.String("dir", "", "results directory with raw.jsonl")
	header := flag.String("header", "", "markdown placed above the tables")
	flag.Parse()
	f, err := os.Open(filepath.Join(*dir, "raw.jsonl"))
	if err != nil {
		fail(err)
	}
	defer f.Close()
	var servers, workloads []string
	rounds := map[[2]string][]loadResult{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var l line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			fail(fmt.Errorf("raw.jsonl: %w", err))
		}
		if !slices.Contains(servers, l.Server) {
			servers = append(servers, l.Server)
		}
		if !slices.Contains(workloads, l.Workload) {
			workloads = append(workloads, l.Workload)
		}
		k := [2]string{l.Server, l.Workload}
		rounds[k] = append(rounds[k], l.Result)
	}
	if err := sc.Err(); err != nil {
		fail(err)
	}
	got := map[[2]string]loadResult{}
	for k, rs := range rounds {
		slices.SortFunc(rs, func(a, b loadResult) int { return cmp.Compare(a.RPS, b.RPS) })
		got[k] = rs[(len(rs)-1)/2]
	}

	var md strings.Builder
	if *header != "" {
		md.WriteString(*header + "\n\n")
	}
	md.WriteString("## Throughput and latency\n\n| Workload |")
	for _, s := range servers {
		fmt.Fprintf(&md, " %s req/s | %s p50 | %s p99 |", s, s, s)
	}
	md.WriteString("\n|---|")
	md.WriteString(strings.Repeat("--:|--:|--:|", len(servers)))
	md.WriteString("\n")
	for _, w := range workloads {
		fmt.Fprintf(&md, "| %s |", w)
		for _, s := range servers {
			r, ok := got[[2]string{s, w}]
			if !ok {
				md.WriteString(" n/a | n/a | n/a |")
				continue
			}
			fmt.Fprintf(&md, " %s | %s | %s |", rps(r.RPS), ms(r.P50us), ms(r.P99us))
		}
		md.WriteString("\n")
	}

	md.WriteString("\n## Fletch throughput as a percentage of each server\n\n| Workload |")
	var others []string
	for _, s := range servers {
		if s != subject {
			others = append(others, s)
			fmt.Fprintf(&md, " vs %s |", s)
		}
	}
	md.WriteString("\n|---|" + strings.Repeat("--:|", len(others)) + "\n")
	for _, w := range workloads {
		fmt.Fprintf(&md, "| %s |", w)
		fr, ok := got[[2]string{subject, w}]
		for _, s := range others {
			r, ok2 := got[[2]string{s, w}]
			if !ok || !ok2 || r.RPS == 0 {
				md.WriteString(" n/a |")
				continue
			}
			fmt.Fprintf(&md, " %.0f%% |", 100*fr.RPS/r.RPS)
		}
		md.WriteString("\n")
	}

	md.WriteString("\n## Spread of req/s over rounds (min to max)\n\n| Workload |")
	for _, s := range servers {
		fmt.Fprintf(&md, " %s |", s)
	}
	md.WriteString("\n|---|" + strings.Repeat("--:|", len(servers)) + "\n")
	for _, w := range workloads {
		fmt.Fprintf(&md, "| %s |", w)
		for _, s := range servers {
			rs := rounds[[2]string{s, w}]
			if len(rs) == 0 {
				md.WriteString(" n/a |")
				continue
			}
			fmt.Fprintf(&md, " %s to %s (%d) |", rps(rs[0].RPS), rps(rs[len(rs)-1].RPS), len(rs))
		}
		md.WriteString("\n")
	}

	md.WriteString("\n## Run health (median round)\n\n| Server | Workload | Requests | Errors | Non-200 | Bad body | Loadgen CPU |\n|---|---|--:|--:|--:|--:|--:|\n")
	for _, s := range servers {
		for _, w := range workloads {
			if r, ok := got[[2]string{s, w}]; ok {
				fmt.Fprintf(&md, "| %s | %s | %d | %d | %d | %d | %.0f%% |\n", s, w, r.Requests, r.Errors, r.Non200, r.BadBody, 100*r.LoadgenCPU)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(*dir, "results.md"), []byte(md.String()), 0o644); err != nil {
		fail(err)
	}

	out := map[string]map[string]loadResult{}
	for k, r := range got {
		if out[k[0]] == nil {
			out[k[0]] = map[string]loadResult{}
		}
		out[k[0]][k[1]] = r
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	if err := os.WriteFile(filepath.Join(*dir, "results.json"), b, 0o644); err != nil {
		fail(err)
	}
	fmt.Print(md.String())
}

func rps(v float64) string {
	s := fmt.Sprintf("%.0f", v)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func ms(us float64) string { return fmt.Sprintf("%.2f ms", us/1000) }

func fail(err error) {
	fmt.Fprintln(os.Stderr, "report:", err)
	os.Exit(1)
}
