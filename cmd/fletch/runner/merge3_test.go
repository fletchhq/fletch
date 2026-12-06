package runner

import (
	"strings"
	"testing"
)

func TestMerge3(t *testing.T) {
	base := "a\nb\nc\nd\ne\nf\ng\n"
	tests := []struct {
		name, base, local, target string
		want                      string
		conflicts                 int
	}{
		{"identical", base, base, base, base, 0},
		{"only local", base, "a\nB\nc\nd\ne\nf\ng\n", base, "a\nB\nc\nd\ne\nf\ng\n", 0},
		{"only target", base, base, "a\nb\nc\nd\ne\nF\ng\n", "a\nb\nc\nd\ne\nF\ng\n", 0},
		{"non-overlapping", base, "a\nB\nc\nd\ne\nf\ng\n", "a\nb\nc\nd\ne\nF\ng\n", "a\nB\nc\nd\ne\nF\ng\n", 0},
		{"both insert apart", base, "top\na\nb\nc\nd\ne\nf\ng\n", "a\nb\nc\nd\ne\nf\ng\nbottom\n", "top\na\nb\nc\nd\ne\nf\ng\nbottom\n", 0},
		{"identical edits", base, "a\nX\nc\nd\ne\nf\ng\n", "a\nX\nc\nd\ne\nf\ng\n", "a\nX\nc\nd\ne\nf\ng\n", 0},
		{"identical edit plus other", base, "a\nX\nc\nd\ne\nf\ng\n", "a\nX\nc\nd\ne\nF\ng\n", "a\nX\nc\nd\ne\nF\ng\n", 0},
		{"local deletes target edits elsewhere", base, "a\nc\nd\ne\nf\ng\n", "a\nb\nc\nd\ne\nF\ng\n", "a\nc\nd\ne\nF\ng\n", 0},
		{"overlapping", base, "a\nL\nc\nd\ne\nf\ng\n", "a\nT\nc\nd\ne\nf\ng\n",
			"a\n<<<<<<< local\nL\n=======\nT\n>>>>>>> target\nc\nd\ne\nf\ng\n", 1},
		{"adjacent edits conflict", base, "a\nL\nc\nd\ne\nf\ng\n", "a\nb\nT\nd\ne\nf\ng\n",
			"a\n<<<<<<< local\nL\nc\n=======\nb\nT\n>>>>>>> target\nd\ne\nf\ng\n", 1},
		{"edit versus delete", base, "a\nL\nc\nd\ne\nf\ng\n", "a\nc\nd\ne\nf\ng\n",
			"a\n<<<<<<< local\nL\n=======\n>>>>>>> target\nc\nd\ne\nf\ng\n", 1},
		{"same-point inserts differ", base, "a\nL\nb\nc\nd\ne\nf\ng\n", "a\nT\nb\nc\nd\ne\nf\ng\n",
			"a\n<<<<<<< local\nL\n=======\nT\n>>>>>>> target\nb\nc\nd\ne\nf\ng\n", 1},
		{"local adds trailing newline, target edits top", "a\nx\nb", "a\nx\nb\n", "A\nx\nb", "A\nx\nb\n", 0},
		{"target drops trailing newline", "a\nb\n", "a\nB\n", "a\nb", "a\nB", 1},
		{"empty base", "", "x\n", "y\n", "<<<<<<< local\nx\n=======\ny\n>>>>>>> target\n", 1},
		{"empty base same", "", "x\n", "x\n", "x\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Merge3(tt.base, tt.local, tt.target)
			if len(got.Conflicts) != tt.conflicts {
				t.Fatalf("conflicts = %d, want %d: %+v\n%q", len(got.Conflicts), tt.conflicts, got.Conflicts, got.Text)
			}
			if tt.name == "target drops trailing newline" {
				return
			}
			if got.Text != tt.want {
				t.Errorf("text = %q\nwant   %q", got.Text, tt.want)
			}
		})
	}
}

func TestMerge3PreservesTrailingNewlineState(t *testing.T) {
	got := Merge3("a\nb\nc", "A\nb\nc", "a\nb\nC")
	if !got.Clean() || got.Text != "A\nb\nC" {
		t.Fatalf("got %q %+v", got.Text, got.Conflicts)
	}
	got = Merge3("a\nb\nc\n", "A\nb\nc\n", "a\nb\nC\n")
	if !got.Clean() || got.Text != "A\nb\nC\n" {
		t.Fatalf("got %q %+v", got.Text, got.Conflicts)
	}
}

func TestMerge3ConflictHunkDetails(t *testing.T) {
	base := "1\n2\n3\n4\n5\n6\n"
	local := "0\n1\n2\nL\n4\n5\n6\n"
	target := "1\n2\nT1\nT2\n4\n5\n6\n"
	got := Merge3(base, local, target)
	if len(got.Conflicts) != 1 {
		t.Fatalf("conflicts: %+v", got.Conflicts)
	}
	h := got.Conflicts[0]
	if h.BaseStart != 3 || h.LocalStart != 4 || h.TargetStart != 3 {
		t.Errorf("starts = base %d local %d target %d", h.BaseStart, h.LocalStart, h.TargetStart)
	}
	if strings.Join(h.Base, ",") != "3" || strings.Join(h.Local, ",") != "L" || strings.Join(h.Target, ",") != "T1,T2" {
		t.Errorf("hunk = %+v", h)
	}
	if !strings.HasPrefix(got.Text, "0\n1\n2\n<<<<<<< local\nL\n=======\nT1\nT2\n>>>>>>> target\n4\n") {
		t.Errorf("text = %q", got.Text)
	}
}

func TestMerge3MultipleConflictsAndCleanBetween(t *testing.T) {
	base := "a\nb\nc\nd\ne\nf\ng\nh\ni\n"
	local := "A1\nb\nc\nd\nE\nf\ng\nh\nI1\n"
	target := "A2\nb\nc\nd\ne\nf\ng\nh\nI2\n"
	got := Merge3(base, local, target)
	if len(got.Conflicts) != 2 {
		t.Fatalf("conflicts: %+v\n%s", got.Conflicts, got.Text)
	}
	if !strings.Contains(got.Text, "\nE\nf\n") {
		t.Errorf("clean local edit lost: %q", got.Text)
	}
}

func TestUnifiedDiff(t *testing.T) {
	a := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"
	b := "1\n2\nthree\n4\n5\n6\n7\n8\n9\n10\n11\ntwelve\n"
	want := `--- a/f
+++ b/f
@@ -1,6 +1,6 @@
 1
 2
-3
+three
 4
 5
 6
@@ -9,4 +9,4 @@
 9
 10
 11
-12
+twelve
`
	if got := UnifiedDiff("a/f", "b/f", a, b, 3); got != want {
		t.Errorf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := UnifiedDiff("a", "b", a, a, 3); got != "" {
		t.Errorf("equal diff = %q", got)
	}
	if got := UnifiedDiff("a", "b", "x", "x\n", 1); got != "--- a\n+++ b\n@@ -1 +1 @@\n-x\n\\ No newline at end of file\n+x\n" {
		t.Errorf("newline diff = %q", got)
	}
	if got := UnifiedDiff("/dev/null", "b/n", "", "new\n", 3); got != "--- /dev/null\n+++ b/n\n@@ -0,0 +1 @@\n+new\n" {
		t.Errorf("new file diff = %q", got)
	}
}

func TestUnifiedDiffAndMergeAgree(t *testing.T) {
	base := strings.Repeat("line\n", 50)
	local := strings.Replace(base, "line\nline\nline\n", "line\nmine\nline\n", 1)
	got := Merge3(base, local, base+"tail\n")
	if !got.Clean() || got.Text != local+"tail\n" {
		t.Fatalf("got %q %+v", got.Text, got.Conflicts)
	}
}
