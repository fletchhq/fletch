package main

import (
	"context"
	"strconv"

	"github.com/fletchhq/fletch/live"
)

type Todo struct {
	ID    int
	Title string
	Done  bool
}

type ToggleTodo struct{ ID int }

// Authorize lets any visitor of this demo toggle a todo.
func (ToggleTodo) Authorize(context.Context) error { return nil }

// NewTodo is the input of the add form.
type NewTodo struct {
	Title string `form:"title" validate:"required,max=40"`
}

// Authorize lets any visitor of this demo add a todo.
func (*NewTodo) Authorize(context.Context) error { return nil }

// Counter is a Live view: a counter, a keyed todo list, and an add form
// with an optimistic saving flag.
type Counter struct {
	Count  int
	Todos  []Todo
	Open   live.Local[bool]
	Note   live.Shared[string]
	Draft  live.Local[string]
	Saving live.Shared[bool]
	next   int
}

func (c *Counter) Mount(ctx *live.Ctx) error {
	c.Todos = []Todo{{ID: 1, Title: "Write ADR"}, {ID: 2, Title: "Ship runtime"}}
	c.next = 3
	c.Note.Set("hello")
	return nil
}

// Recover keeps the draft a visitor was typing across a server restart.
func (c *Counter) Recover(ctx *live.Ctx, r live.Recovery) error {
	r.Signal(&c.Draft)
	return nil
}

func (c *Counter) Inc(ctx context.Context) error { c.Count++; return nil }

func (c *Counter) Create(ctx context.Context, in *NewTodo) error {
	c.Todos = append(c.Todos, Todo{ID: c.next, Title: in.Title})
	c.next++
	c.Draft.Set("")
	c.Saving.Set(false)
	return nil
}

func (c *Counter) Add(ctx context.Context) error {
	c.Todos = append(c.Todos, Todo{ID: c.next, Title: "Todo " + strconv.Itoa(c.next)})
	c.next++
	return nil
}

func (c *Counter) Toggle(ctx context.Context, in *ToggleTodo) error {
	for i := range c.Todos {
		if c.Todos[i].ID == in.ID {
			c.Todos[i].Done = !c.Todos[i].Done
		}
	}
	return nil
}
