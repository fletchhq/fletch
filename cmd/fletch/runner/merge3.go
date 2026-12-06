package runner

import (
	"fmt"
	"strings"
)

// ConflictHunk is one region both sides changed differently. Line numbers
// are 1-based positions in the base, local, and target texts; lines carry no
// terminator.
type ConflictHunk struct {
	BaseStart   int      `json:"base_start"`
	LocalStart  int      `json:"local_start"`
	TargetStart int      `json:"target_start"`
	Base        []string `json:"base"`
	Local       []string `json:"local"`
	Target      []string `json:"target"`
}

// MergeResult is the outcome of Merge3. Text is the merged file; when there
// are conflicts it holds them as <<<<<<< local / ======= / >>>>>>> target
// blocks, so callers decide whether it may be written anywhere.
type MergeResult struct {
	Text      string
	Conflicts []ConflictHunk
}

// Clean reports whether the merge needed no manual resolution.
func (r MergeResult) Clean() bool { return len(r.Conflicts) == 0 }

// Merge3 merges local and target, two edits of base, line by line. Edits in
// different places merge; identical edits merge; edits that touch or overlap
// and differ become conflicts. Lines keep their terminators when compared,
// so a missing trailing newline is an edit like any other.
func Merge3(base, local, target string) MergeResult {
	switch {
	case local == target:
		return MergeResult{Text: local}
	case base == local:
		return MergeResult{Text: target}
	case base == target:
		return MergeResult{Text: local}
	}
	b, l, t := splitLines(base), splitLines(local), splitLines(target)
	lh, th := diffHunks(b, l), diffHunks(b, t)

	var out strings.Builder
	var res MergeResult
	pos, i, j, deltaL, deltaT := 0, 0, 0, 0, 0
	for i < len(lh) || j < len(th) {
		var cs int
		switch {
		case j >= len(th) || (i < len(lh) && lh[i].bs <= th[j].bs):
			cs = lh[i].bs
		default:
			cs = th[j].bs
		}
		ce := cs
		i0, j0 := i, j
		for {
			switch {
			case i < len(lh) && lh[i].bs <= ce:
				ce = max(ce, lh[i].be)
				i++
			case j < len(th) && th[j].bs <= ce:
				ce = max(ce, th[j].be)
				j++
			default:
				goto clustered
			}
		}
	clustered:
		lc, tc := lh[i0:i], th[j0:j]
		for _, ln := range b[pos:cs] {
			out.WriteString(ln)
		}
		pos = ce
		lt, tt := applyHunks(b, cs, ce, lc), applyHunks(b, cs, ce, tc)
		switch {
		case len(lc) == 0:
			writeLines(&out, tt)
		case len(tc) == 0:
			writeLines(&out, lt)
		case slicesEqual(lt, tt):
			writeLines(&out, lt)
		default:
			res.Conflicts = append(res.Conflicts, ConflictHunk{
				BaseStart:   cs + 1,
				LocalStart:  cs + deltaL + 1,
				TargetStart: cs + deltaT + 1,
				Base:        trimLines(b[cs:ce]),
				Local:       trimLines(lt),
				Target:      trimLines(tt),
			})
			out.WriteString("<<<<<<< local\n")
			writeTerminated(&out, lt)
			out.WriteString("=======\n")
			writeTerminated(&out, tt)
			out.WriteString(">>>>>>> target\n")
		}
		deltaL += len(lt) - (ce - cs)
		deltaT += len(tt) - (ce - cs)
	}
	for _, ln := range b[pos:] {
		out.WriteString(ln)
	}
	res.Text = out.String()
	return res
}

// splitLines splits s into lines that keep their "\n".
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func writeLines(b *strings.Builder, lines []string) {
	for _, ln := range lines {
		b.WriteString(ln)
	}
}

func writeTerminated(b *strings.Builder, lines []string) {
	for _, ln := range lines {
		b.WriteString(ln)
		if !strings.HasSuffix(ln, "\n") {
			b.WriteString("\n")
		}
	}
}

func trimLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, ln := range lines {
		out[i] = strings.TrimSuffix(ln, "\n")
	}
	return out
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// hunk replaces base[bs:be] with lines.
type hunk struct {
	bs, be int
	lines  []string
}

func applyHunks(base []string, start, end int, hs []hunk) []string {
	var out []string
	cur := start
	for _, h := range hs {
		out = append(out, base[cur:h.bs]...)
		out = append(out, h.lines...)
		cur = h.be
	}
	return append(out, base[cur:end]...)
}

type diffOp struct {
	kind   byte // ' ', '-' or '+'
	ai, bi int  // positions in a and b before the op
}

// maxDiffCells bounds the LCS table; past it the changed middle of the
// texts is treated as one replacement.
const maxDiffCells = 40_000_000

// diffOps returns the edit script turning a into b.
func diffOps(a, b []string) []diffOp {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	for k := 0; k < pre; k++ {
		ops = append(ops, diffOp{' ', k, k})
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	n, m := len(ma), len(mb)
	switch {
	case n == 0 || m == 0 || (n+1)*(m+1) > maxDiffCells:
		for k := 0; k < n; k++ {
			ops = append(ops, diffOp{'-', pre + k, pre})
		}
		for k := 0; k < m; k++ {
			ops = append(ops, diffOp{'+', pre + n, pre + k})
		}
	default:
		w := m + 1
		lcs := make([]int32, (n+1)*w)
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if ma[i] == mb[j] {
					lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
				} else {
					lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && ma[i] == mb[j]:
				ops = append(ops, diffOp{' ', pre + i, pre + j})
				i++
				j++
			case i < n && (j >= m || lcs[(i+1)*w+j] >= lcs[i*w+j+1]):
				ops = append(ops, diffOp{'-', pre + i, pre + j})
				i++
			default:
				ops = append(ops, diffOp{'+', pre + i, pre + j})
				j++
			}
		}
	}
	for k := 0; k < suf; k++ {
		ops = append(ops, diffOp{' ', len(a) - suf + k, len(b) - suf + k})
	}
	return ops
}

// diffHunks returns the changes that turn a into b, ordered by position.
func diffHunks(a, b []string) []hunk {
	var hs []hunk
	var cur *hunk
	for _, op := range diffOps(a, b) {
		if op.kind == ' ' {
			cur = nil
			continue
		}
		if cur == nil {
			hs = append(hs, hunk{bs: op.ai, be: op.ai})
			cur = &hs[len(hs)-1]
		}
		if op.kind == '-' {
			cur.be = op.ai + 1
		} else {
			cur.lines = append(cur.lines, b[op.bi])
		}
	}
	return hs
}

// UnifiedDiff renders the difference between a and b as a unified diff with
// contextLines of context, or "" when they are equal.
func UnifiedDiff(aName, bName, a, b string, contextLines int) string {
	ctx := max(contextLines, 0)
	al, bl := splitLines(a), splitLines(b)
	ops := diffOps(al, bl)
	var out strings.Builder
	n := len(ops)
	for i := 0; i < n; {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(i-ctx, 0)
		last, j := i, i
		for j < n {
			if ops[j].kind != ' ' {
				last = j
				j++
				continue
			}
			k := j
			for k < n && ops[k].kind == ' ' {
				k++
			}
			if k == n || k-j > 2*ctx {
				break
			}
			j = k
		}
		end := min(n, last+1+ctx)
		if out.Len() == 0 {
			fmt.Fprintf(&out, "--- %s\n+++ %s\n", aName, bName)
		}
		writeUnifiedHunk(&out, ops[start:end], al, bl)
		i = last + 1
	}
	return out.String()
}

func writeUnifiedHunk(out *strings.Builder, ops []diffOp, a, b []string) {
	ac, bc := 0, 0
	for _, op := range ops {
		if op.kind != '+' {
			ac++
		}
		if op.kind != '-' {
			bc++
		}
	}
	as, bs := ops[0].ai, ops[0].bi
	if ac > 0 {
		as++
	}
	if bc > 0 {
		bs++
	}
	fmt.Fprintf(out, "@@ -%s +%s @@\n", unifiedRange(as, ac), unifiedRange(bs, bc))
	for _, op := range ops {
		line := ""
		if op.kind == '+' {
			line = b[op.bi]
		} else {
			line = a[op.ai]
		}
		out.WriteByte(op.kind)
		out.WriteString(line)
		if !strings.HasSuffix(line, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

func unifiedRange(start, count int) string {
	if count == 1 {
		return fmt.Sprint(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}
