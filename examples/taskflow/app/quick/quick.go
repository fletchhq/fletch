// Package quick parses the quick-add line of a task: a title with an
// @assignee, #tags, and a due:date mixed in.
package quick

import (
	"slices"
	"strings"
	"time"
)

// Task is what Parse found in a quick-add line.
type Task struct {
	// Title is the line without the @, #, and due: words.
	Title string
	// Assignee is the handle after the first @, without the @.
	Assignee string
	// Tags are the words after #, lower case, in order, without repeats.
	Tags []string
	// Due is the text after due:, such as "fri" or "2026-12-04".
	Due string
}

// Parse reads "Fix login @chris #bug due:fri".
//
// A word is special only when it starts with @, #, or due: and has a name
// after it; every other word, such as an email address, stays in the title.
// The first @ and the first due: win; later ones are dropped.
func Parse(line string) Task {
	var t Task
	var title []string
	for _, w := range strings.Fields(line) {
		switch {
		case strings.HasPrefix(w, "@") && validName(w[1:]):
			if t.Assignee == "" {
				t.Assignee = w[1:]
			}
		case strings.HasPrefix(w, "#") && validName(w[1:]):
			if tag := strings.ToLower(w[1:]); !slices.Contains(t.Tags, tag) {
				t.Tags = append(t.Tags, tag)
			}
		case len(w) > 4 && strings.EqualFold(w[:4], "due:"):
			if t.Due == "" {
				t.Due = strings.ToLower(w[4:])
			}
		default:
			title = append(title, w)
		}
	}
	t.Title = strings.Join(title, " ")
	return t
}

func validName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "sunday": time.Sunday,
	"mon": time.Monday, "monday": time.Monday,
	"tue": time.Tuesday, "tues": time.Tuesday, "tuesday": time.Tuesday,
	"wed": time.Wednesday, "wednesday": time.Wednesday,
	"thu": time.Thursday, "thur": time.Thursday, "thurs": time.Thursday, "thursday": time.Thursday,
	"fri": time.Friday, "friday": time.Friday,
	"sat": time.Saturday, "saturday": time.Saturday,
}

// DueOn turns the Due text into a YYYY-MM-DD date, counting from now's
// date. It knows today, tomorrow, weekday names (the next one after today),
// and YYYY-MM-DD. It reports false for anything else, and for an empty Due.
func (t Task) DueOn(now time.Time) (string, bool) {
	const layout = "2006-01-02"
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch t.Due {
	case "":
		return "", false
	case "today":
		return today.Format(layout), true
	case "tomorrow", "tmr":
		return today.AddDate(0, 0, 1).Format(layout), true
	}
	if wd, ok := weekdays[t.Due]; ok {
		days := (int(wd) - int(today.Weekday()) + 7) % 7
		if days == 0 {
			days = 7
		}
		return today.AddDate(0, 0, days).Format(layout), true
	}
	if d, err := time.Parse(layout, t.Due); err == nil {
		return d.Format(layout), true
	}
	return "", false
}
