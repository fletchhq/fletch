package main

import (
	"errors"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/fletchhq/fletch/ax"
)

type schemaColumn struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	NotNull    bool   `json:"not_null,omitempty"`
	PrimaryKey bool   `json:"primary_key,omitempty"`
	Default    string `json:"default,omitempty"`
}

type schemaFK struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"ref_table"`
	RefColumns []string `json:"ref_columns,omitempty"`
}

type schemaIndex struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique,omitempty"`
}

type schemaTable struct {
	Name        string         `json:"name"`
	Module      string         `json:"module,omitempty"`
	Columns     []schemaColumn `json:"columns"`
	ForeignKeys []schemaFK     `json:"foreign_keys,omitempty"`
	Indexes     []schemaIndex  `json:"indexes,omitempty"`
}

type schemaResult struct {
	File   string        `json:"file"`
	Tables []schemaTable `json:"tables"`
	// Source is "nock" when the tables come from the modules' schema.go
	// files; Snapshot then says whether a migration covers them.
	Source   string          `json:"source,omitempty"`
	Snapshot *schemaSnapshot `json:"snapshot,omitempty"`
}

// schemaSnapshot compares the declared schema with the last generated
// migration.
type schemaSnapshot struct {
	File    string   `json:"file"`
	InSync  bool     `json:"in_sync"`
	Pending []string `json:"pending,omitempty"`
}

var (
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	sqlBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	createTableRE   = regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."` + "`" + `]+)\s*\(`)
	createIndexRE   = regexp.MustCompile(`(?i)CREATE\s+(UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."` + "`" + `]+)\s+ON\s+([\w."` + "`" + `]+)\s*\(([^)]*)\)`)
	referencesRE    = regexp.MustCompile(`(?i)REFERENCES\s+([\w."` + "`" + `]+)\s*(?:\(([^)]*)\))?`)
	foreignKeyRE    = regexp.MustCompile(`(?i)FOREIGN\s+KEY\s*\(([^)]*)\)`)
	primaryKeyRE    = regexp.MustCompile(`(?i)PRIMARY\s+KEY\s*\(([^)]*)\)`)
	defaultRE       = regexp.MustCompile(`(?i)\bDEFAULT\s+('(?:[^']|'')*'|\([^)]*\)|\S+)`)
)

// readSchema parses the CREATE TABLE and CREATE INDEX statements of an
// Atlas schema file. It reads the common subset of SQLite and Postgres DDL
// that a schema.sql holds; it is a view for agents, not a validator.
func readSchema(path, only string) (schemaResult, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return schemaResult{}, &ax.ToolError{Code: "no_schema", Message: path + " does not exist", Hint: "write the desired schema to db/schema.sql"}
	}
	if err != nil {
		return schemaResult{}, err
	}
	src := sqlBlockComment.ReplaceAllString(string(b), " ")
	src = sqlLineComment.ReplaceAllString(src, "")
	res := schemaResult{File: path, Tables: []schemaTable{}}
	byName := map[string]int{}
	for _, m := range createTableRE.FindAllStringSubmatchIndex(src, -1) {
		name := unquoteIdent(src[m[2]:m[3]])
		body, ok := parenBody(src, m[1]-1)
		if !ok {
			continue
		}
		t := schemaTable{Name: name, Columns: []schemaColumn{}}
		var pk []string
		for _, def := range splitTopLevel(body) {
			upper := strings.ToUpper(def)
			switch {
			case strings.HasPrefix(upper, "CONSTRAINT"), strings.HasPrefix(upper, "PRIMARY KEY"),
				strings.HasPrefix(upper, "FOREIGN KEY"), strings.HasPrefix(upper, "UNIQUE"), strings.HasPrefix(upper, "CHECK"):
				if fk := foreignKeyRE.FindStringSubmatch(def); fk != nil {
					if ref := referencesRE.FindStringSubmatch(def); ref != nil {
						t.ForeignKeys = append(t.ForeignKeys, schemaFK{Columns: identList(fk[1]), RefTable: unquoteIdent(ref[1]), RefColumns: identList(ref[2])})
					}
				}
				if p := primaryKeyRE.FindStringSubmatch(def); p != nil {
					pk = identList(p[1])
				}
			default:
				fields := strings.Fields(def)
				col := schemaColumn{Name: unquoteIdent(fields[0])}
				if len(fields) > 1 && !isConstraintWord(fields[1]) {
					col.Type = fields[1]
				}
				col.NotNull = strings.Contains(upper, "NOT NULL")
				col.PrimaryKey = strings.Contains(upper, "PRIMARY KEY")
				if d := defaultRE.FindStringSubmatch(def); d != nil {
					col.Default = d[1]
				}
				if ref := referencesRE.FindStringSubmatch(def); ref != nil {
					t.ForeignKeys = append(t.ForeignKeys, schemaFK{Columns: []string{col.Name}, RefTable: unquoteIdent(ref[1]), RefColumns: identList(ref[2])})
				}
				t.Columns = append(t.Columns, col)
			}
		}
		for i := range t.Columns {
			for _, p := range pk {
				if t.Columns[i].Name == p {
					t.Columns[i].PrimaryKey = true
				}
			}
		}
		byName[name] = len(res.Tables)
		res.Tables = append(res.Tables, t)
	}
	for _, m := range createIndexRE.FindAllStringSubmatch(src, -1) {
		i, ok := byName[unquoteIdent(m[3])]
		if !ok {
			continue
		}
		res.Tables[i].Indexes = append(res.Tables[i].Indexes, schemaIndex{Name: unquoteIdent(m[2]), Columns: identList(m[4]), Unique: m[1] != ""})
	}
	if only != "" {
		i, ok := byName[only]
		if !ok {
			return schemaResult{}, &ax.ToolError{Code: "no_table", Message: "db/schema.sql has no table " + only}
		}
		res.Tables = res.Tables[i : i+1]
	}
	return res, nil
}

func isConstraintWord(w string) bool {
	switch strings.ToUpper(w) {
	case "PRIMARY", "NOT", "NULL", "UNIQUE", "REFERENCES", "DEFAULT", "CHECK", "CONSTRAINT":
		return true
	}
	return false
}

// parenBody returns the text inside the parenthesis that opens at open.
func parenBody(s string, open int) (string, bool) {
	depth := 0
	inStr := false
	for i := open; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], true
			}
		}
	}
	return "", false
}

// splitTopLevel splits a table body at commas outside parentheses.
func splitTopLevel(body string) []string {
	var out []string
	depth, start := 0, 0
	inStr := false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case c == '\'':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			out = appendDef(out, body[start:i])
			start = i + 1
		}
	}
	return appendDef(out, body[start:])
}

func appendDef(out []string, def string) []string {
	def = strings.Join(strings.Fields(def), " ")
	if def == "" {
		return out
	}
	return append(out, def)
}

func identList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if f := strings.Fields(p); len(f) > 0 {
			out = append(out, unquoteIdent(f[0]))
		}
	}
	return out
}

func unquoteIdent(s string) string { return strings.Trim(s, "\"`[]") }
