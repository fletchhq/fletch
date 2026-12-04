# Live components

A Live page is a Crest view plus Go state that lives on the server for each browser session. Events go over a WebSocket; the server sends back small diffs.

## A page

```go
type Counter struct {
	Count int
	Open  live.Local[bool]
	Draft live.Local[string]
	Saving live.Shared[bool]
}

func (c *Counter) Mount(ctx *live.Ctx) error { return nil }

func (c *Counter) Inc(ctx context.Context) error { c.Count++; return nil }
```

Mount it as a named route:

```go
fletch.MountLive(r, "counter", "/counter", func() live.Component { return &Counter{} })
```

`fletch.DB(ctx)` works inside Mount and actions.

## Actions

An action is a method that takes `context.Context` and, optionally, one typed input pointer. The input type must have `Authorize(context.Context) error` (or embed `fletch.Public`); it runs before the action.

```crest
<button on:click={c.Inc}>+</button>
<li on:click={c.Toggle(ToggleTodo{ID: t.ID})}>{t.Title}</li>
<form on:submit={$saving = true; c.Create}>
  <input name="title" bind:value={$draft}>
</form>
```

Form field names must be fields of the action's input (W0302).

## Signals

- `live.Local[T]`: client state, such as an open menu. The browser changes it without a round trip.
- `live.Shared[T]`: state both sides read and write.
- Templates read and set them as `$name`: `show={$open}`, `on:click={$open = !$open}`, `text={$draft}`, `class:busy={$saving}`.
- An unknown `$name` is W0303.
- Alpine.js components can read and write signals with `$fletch.signal("Open")`; see `alpine.md`.

## Keyed lists

`{for _, t := range c.Todos key t.ID}` keeps each row's DOM node, focus, and input state when rows move.

## Reconnect and recovery

After a restart or a lost connection, the client rejoins. A page that implements `Recover(*live.Ctx, live.Recovery) error` gets the client's last signals and form values back, for example `r.Signal(&c.Draft)`.

## Options

`live.WithMaxSessions`, `live.WithMaxDetached`, `live.WithGrace`, `live.WithReplay`, and `live.WithMailbox` bound memory and reconnect behavior.

## Debugging

- `fletch inspect components --json` lists components.
- With `fletch dev` running, the `live_state` and `last_error` tools show a session and the last failure.

On more than one node, see multi-node for sticky routing, shared pub/sub, and `fletch state plan`, which reports whether a deploy resumes, re-renders, or remounts each component.
