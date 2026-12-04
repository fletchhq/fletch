# Crest templates

A `.crest` file is HTML with Go expressions. The compiler turns `name.crest` into `name_crest.go` beside it: a typed Go file that `go build` checks like any other. Generated files are committed, so builds never need the compiler.

## Pairing with Go

`task_board.crest` renders the Go type `TaskBoard` declared in the same package. Expressions use the receiver name of that type's methods (`b` for `func (b *TaskBoard) ...`).

```crest
<section>
  <h1>{b.Name}</h1>
  <p class:done={b.Done}>{len(b.Tasks)} tasks</p>
</section>
```

## Expressions

- `{expr}` prints an escaped Go expression.
- `attr={expr}` sets an attribute; `class:name={cond}` toggles one class.
- `asset("app.css")` resolves an asset URL through the app's asset resolver. `fletch check` reports W0401 when the file is not under `assets/`.

## Control flow

```crest
{if b.Count > 0}<p>positive</p>{else}<p>zero</p>{/if}
<ul>
  {for _, t := range b.Tasks key t.ID}
    <li>{t.Title}</li>
  {/for}
</ul>
```

A `{for}` without `key` diffs rows by position (warning W0310). Use a stable key.

## Components and slots

A tag that starts with an upper-case letter is a component of the same package. Attributes set its fields; children fill its default `<slot />`, and `<slot:name>` fills a named slot.

```crest
<Card title="Tasks">
  <slot:header><h2>Board</h2></slot:header>
  <p>body</p>
</Card>
```

A component of another package is a qualified tag, `<components.Badge>`. A `.go` file of the template's package must import that package; a blank import such as `_ "example.com/app/ui/components"` is enough (W0308 otherwise). The qualifier is the import's name: with `import ui "example.com/app/ui/components"` the tag is `<ui.Badge>`, and the generated file imports the package under that name. Qualified tags take props, children, named slots, and handlers like local ones, in both `Render` and Live.

```crest
<ui.Panel title="Board">
  <slot:header><h2 on:click={p.Refresh}>Board</h2></slot:header>
  <ui.Badge tone="ok" />
</ui.Panel>
```

The compiler reads the imported package's structs, so a misspelled prop or slot is W0308 with that struct's fields, and an unknown type lists the package's exported structs. A type alias such as `type Badge = components.Badge` is followed the same way, so `<Badge>` is checked too; the qualified tag makes the alias unnecessary. `<ui.badge>` with an imported `ui` is W0308: the type name must be exported. Tags with a hyphen (`<my-element>`), HTML and SVG tags, and `f:` elements are never components.

A template in the same package, such as `<Layout>` in `ui/emails/`, is an unqualified tag. Email templates (`fletch make email <name>`) compile like any other `.crest` file; render one with `mail.RenderHTML(ctx, emails.Welcome{...})` (see [modules.md](modules.md)).

A component declares a named slot with `<slot name="head" />` and a `Head crest.Component` field; `<slot:head>` fills it. An unfilled slot renders its fallback children, or nothing.

## Generating and checking

- `fletch gen` (or `crest gen` without Fletch) writes `_crest.go` files.
- `fletch check --json` compiles every template and type-checks the generated code. A Go error in a `_crest.go` file is reported at its `.crest` line and column (code `GO`).
- W0300 parse error, W0301 invalid expression, W0302 form field not in the action input, W0303 unknown signal, W0304 to W0313 handler, binding, and slot rules. W0313 also rejects a Go value in an Alpine directive (`x-data={...}`, `@click={...}`, `:class={...}`); quoted Alpine attributes pass through unchanged (see `alpine.md`).
