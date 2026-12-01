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

// Counter is a Live view: a counter and a keyed todo list.
type Counter struct {
	Count int
	Todos []Todo
	Open  live.Local[bool]
	Note  live.Shared[string]
	next  int
}

func (c *Counter) Mount(ctx *live.Ctx) error {
	c.Todos = []Todo{{ID: 1, Title: "Write ADR"}, {ID: 2, Title: "Ship runtime"}}
	c.next = 3
	c.Note.Set("hello")
	return nil
}

func (c *Counter) Inc(ctx context.Context) error { c.Count++; return nil }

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
