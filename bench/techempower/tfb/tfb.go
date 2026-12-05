// Package tfb holds what every TechEmpower Framework Benchmarks server in
// this suite shares: the official schema and seed data, the row types, and
// the parsing rules of the query parameters.
package tfb

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// WorldRows is the size of the World table.
const WorldRows = 10000

// HelloWorld is the plaintext body and the JSON message.
const HelloWorld = "Hello, World!"

// AdditionalFortune is the fortune every /fortunes response adds.
const AdditionalFortune = "Additional fortune added at request time."

// World is a row of the World table.
//
//fletch:json
type World struct {
	ID           int32 `json:"id"`
	RandomNumber int32 `json:"randomNumber"`
}

// Worlds is the body of /queries, /updates, and /cached-worlds.
//
//fletch:json
type Worlds []World

// Fortune is a row of the Fortune table.
type Fortune struct {
	ID      int32
	Message string
}

// Message is the /json body.
//
//fletch:json
type Message struct {
	Message string `json:"message"`
}

// Fortunes are the twelve official rows of the Fortune table.
var Fortunes = []Fortune{
	{1, "fortune: No such file or directory"},
	{2, "A computer scientist is someone who fixes things that aren't broken."},
	{3, "After enough decimal places, nobody gives a damn."},
	{4, "A bad random number generator: 1, 1, 1, 1, 1, 4.33e+67, 1, 1, 1"},
	{5, "A computer program does what you tell it to do, not what you want it to do."},
	{6, "Emacs is a nice operating system, but I prefer UNIX. — Tom Christaensen"},
	{7, "Any program that runs right is obsolete."},
	{8, "A list is only as strong as its weakest link. — Donald Knuth"},
	{9, "Feature: A bug with seniority."},
	{10, "Computers make very fast, very accurate mistakes."},
	{11, `<script>alert("This should not be displayed in a browser alert box.");</script>`},
	{12, "フレームワークのベンチマーク"},
}

// Schema creates the three tables, as the official Postgres setup does.
// /cached-worlds reads cached_world, a copy of world's shape with its own
// rows, so the cached workload never sees rows /updates rewrites.
const Schema = `
DROP TABLE IF EXISTS world;
DROP TABLE IF EXISTS cached_world;
DROP TABLE IF EXISTS fortune;
CREATE TABLE world (
  id integer NOT NULL,
  randomnumber integer NOT NULL DEFAULT 0,
  PRIMARY KEY (id)
);
CREATE TABLE cached_world (
  id integer NOT NULL,
  randomnumber integer NOT NULL DEFAULT 0,
  PRIMARY KEY (id)
);
CREATE TABLE fortune (
  id integer NOT NULL,
  message varchar(2048) NOT NULL,
  PRIMARY KEY (id)
);`

// Seed creates the schema and fills every table.
func Seed(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, Schema); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	for _, t := range []string{"world", "cached_world"} {
		worlds := make([][]any, WorldRows)
		for i := range worlds {
			worlds[i] = []any{int32(i + 1), RandomID()}
		}
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{t}, []string{"id", "randomnumber"}, pgx.CopyFromRows(worlds)); err != nil {
			return fmt.Errorf("seed %s: %w", t, err)
		}
	}
	fortunes := make([][]any, len(Fortunes))
	for i, f := range Fortunes {
		fortunes[i] = []any{f.ID, f.Message}
	}
	if _, err := conn.CopyFrom(ctx, pgx.Identifier{"fortune"}, []string{"id", "message"}, pgx.CopyFromRows(fortunes)); err != nil {
		return fmt.Errorf("seed fortune: %w", err)
	}
	for _, t := range []string{"world", "cached_world", "fortune"} {
		if _, err := conn.Exec(ctx, "VACUUM ANALYZE "+t); err != nil {
			return err
		}
	}
	return nil
}

// RandomID is a uniform World id in 1..10000.
func RandomID() int32 { return rand.Int32N(WorldRows) + 1 }

// DistinctIDs returns n distinct random World ids, sorted, so a batched
// update locks rows in one order and cannot deadlock with another.
func DistinctIDs(n int) []int32 {
	ids := make([]int32, 0, n)
	seen := make(map[int32]struct{}, n)
	for len(ids) < n {
		id := RandomID()
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// NewRandomNumbers gives each world a new random number in 1..10000 that
// differs from its old one and from the new number of every other world in
// ws, as the /updates rules ask: every row really changes, and each gets a
// value of its own.
func NewRandomNumbers(ws []World) {
	var used [WorldRows/64 + 1]uint64
	for i := range ws {
		for {
			n := RandomID()
			if n == ws[i].RandomNumber || used[n>>6]&(1<<(n&63)) != 0 {
				continue
			}
			used[n>>6] |= 1 << (n & 63)
			ws[i].RandomNumber = n
			break
		}
	}
}

// Count parses the queries/count parameter: a number clamped to 1..500,
// and 1 when it is missing or not a number.
func Count(s string) int {
	n, err := strconv.Atoi(s)
	switch {
	case err != nil || n < 1:
		return 1
	case n > 500:
		return 500
	}
	return n
}

// SortFortunes sorts by message, as the spec requires.
func SortFortunes(fs []Fortune) {
	slices.SortFunc(fs, func(a, b Fortune) int { return strings.Compare(a.Message, b.Message) })
}

var updateSQL, updateSQLQ = func() (dollar, question []string) {
	dollar, question = make([]string, 501), make([]string, 501)
	for n := 1; n <= 500; n++ {
		dollar[n], question[n] = buildUpdateSQL(n, true), buildUpdateSQL(n, false)
	}
	return dollar, question
}()

// UpdateSQL is one statement that writes the random numbers of n (1..500)
// worlds, bound as $1,$2 (id, randomnumber) pairs.
func UpdateSQL(n int) string { return updateSQL[n] }

// UpdateSQLQ is UpdateSQL with ? placeholders, for nock.Raw.
func UpdateSQLQ(n int) string { return updateSQLQ[n] }

func buildUpdateSQL(n int, dollar bool) string {
	var b strings.Builder
	b.WriteString("UPDATE world SET randomnumber = v.r FROM (VALUES ")
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		if dollar {
			fmt.Fprintf(&b, "($%d::int,$%d::int)", 2*i+1, 2*i+2)
		} else {
			b.WriteString("(?::int,?::int)")
		}
	}
	b.WriteString(") AS v(id, r) WHERE world.id = v.id")
	return b.String()
}

// UpdateArgs flattens worlds into the arguments of UpdateSQL.
func UpdateArgs(ws []World) []any {
	args := make([]any, 0, 2*len(ws))
	for _, w := range ws {
		args = append(args, w.ID, w.RandomNumber)
	}
	return args
}
