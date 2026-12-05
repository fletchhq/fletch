package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

// errRejectedField is returned when a form submission names a field the
// subject cannot edit: hidden by Can, read-only, or unknown.
var errRejectedField = errors.New("admin: the submission included a field that cannot be edited")

type formHandle interface {
	data(ctx context.Context) views.FormData
	change(ctx context.Context, payload map[string][]string)
	save(ctx context.Context, payload map[string][]string) (redirect string, err error)
	preview(ctx context.Context, field, text string) (string, bool)
	authorize(ctx context.Context, event string) error
	beginUpload(ctx context.Context, field, mt string, size int64) (uploadStart, error)
	finishUpload(ctx context.Context, field, token string) error
	clearUpload(ctx context.Context, field string) error
	search(ctx context.Context, field, q string) error
	pick(ctx context.Context, field, id string) error
}

type fieldMode int

const (
	modeHidden fieldMode = iota
	modeReadOnly
	// modeLocked is the foreign key of a child created from its parent's
	// relation manager: shown, saved, and never taken from the browser.
	modeLocked
	modeEditable
)

type formState[T any, ID comparable] struct {
	rt       *resRT[T, ID]
	create   bool
	id       ID
	row      *T
	version  any
	draft    map[string][]string
	defaults map[string][]string
	errs     map[string]string
	notes    map[string]string
	formErr  string
	reload   string
	parent   *formParent
	tokens   map[string]string
	combos   map[string]views.Combo
}

func (rt *resRT[T, ID]) openForm(ctx context.Context, rawID string, parent *formParent) (formHandle, error) {
	if rt.writer == nil {
		return nil, ErrNotFound
	}
	st := &formState[T, ID]{rt: rt, create: rawID == "", draft: map[string][]string{}, defaults: map[string][]string{}, errs: map[string]string{}, notes: map[string]string{},
		tokens: map[string]string{}, combos: map[string]views.Combo{}}
	if parent != nil && st.create {
		st.parent = parent
		st.draft[parent.field] = []string{parent.value}
	}
	if st.create {
		if err := rt.p.require(ctx, rt.perm("create"), nil); err != nil {
			return nil, err
		}
	} else {
		if err := rt.p.require(ctx, rt.perm("update"), nil); err != nil {
			return nil, err
		}
		id, row, version, err := rt.findVersioned(ctx, rawID)
		if err != nil {
			return nil, err
		}
		if err := rt.p.require(ctx, rt.perm("update"), row); err != nil {
			rt.p.recordDenied(ctx, audit.Event{Action: "admin." + rt.m.kind + ".update", Resource: rt.m.kind + "/" + rt.formatID(id), Metadata: map[string]any{"panel": rt.p.id}})
			return nil, err
		}
		st.id, st.row, st.version = id, row, version
	}
	env := rt.env(false)
	for _, f := range rt.r.fields {
		if fm := f.meta(); fm.onForms && !fm.computed && !st.create {
			st.draft[fm.name] = f.formRaw(env, st.row)
		}
	}
	st.reconcile(ctx, true)
	return st, nil
}

func (st *formState[T, ID]) values(env *renderEnv) Values {
	vals := Values{m: map[string]formValue{}}
	for _, f := range st.rt.r.fields {
		name := f.meta().name
		if raw, ok := st.draft[name]; ok {
			if v, null, err := f.decode(env, raw); err == nil {
				vals.m[name] = formValue{v: v, null: null}
			}
			continue
		}
		if st.row != nil {
			v, ok := f.rowValue(st.row)
			vals.m[name] = formValue{v: v, null: !ok}
		}
	}
	return vals
}

func (st *formState[T, ID]) mode(ctx context.Context, f FieldDef[T], vals Values) fieldMode {
	rt, fm := st.rt, f.meta()
	if st.parent != nil && fm.name == st.parent.field {
		return modeLocked
	}
	if !fm.onForms || fm.computed || !rt.canSee(ctx, f) || !f.visibleWhen(ctx, vals) {
		return modeHidden
	}
	ro := f.readOnlyFor(ctx, st.row) ||
		(fm.target != nil && !rt.targetListable(ctx, fm)) ||
		(fm.upload != nil && rt.p.store == nil) ||
		(fm.canEdit != "" && !rt.p.can(ctx, fm.canEdit)) ||
		(fm.createOnly && !st.create) ||
		(fm.kind == kindStatus && !fm.editable) ||
		(rt.nockBacked && !f.hasAssign())
	if ro {
		if st.create {
			return modeHidden
		}
		return modeReadOnly
	}
	return modeEditable
}

func listKind(kind string) bool {
	switch kind {
	case kindBoolean, kindToggle, kindMultiSelect, kindTags:
		return true
	}
	return false
}

// reconcile re-runs OptionsFunc and DefaultFunc after the draft changed: a
// value no longer among its options is cleared with a note, and a default
// the user has not overridden follows its inputs.
func (st *formState[T, ID]) reconcile(ctx context.Context, clearStale bool) {
	env := st.rt.env(false)
	for range 2 {
		vals := st.values(env)
		for _, f := range st.rt.r.fields {
			fm := f.meta()
			if st.mode(ctx, f, vals) != modeEditable {
				continue
			}
			if fm.hasOptionsFunc && clearStale {
				opts, err := f.options(ctx, vals)
				if err != nil {
					continue
				}
				cur := st.draft[fm.name]
				kept := slices.DeleteFunc(slices.Clone(cur), func(v string) bool {
					o, ok := findOption(opts, v)
					return v != "" && (!ok || o.disabled)
				})
				if len(kept) < len(cur) {
					st.draft[fm.name] = kept
					st.notes[fm.name] = "The previous choice is no longer available and was cleared."
					vals = st.values(env)
				}
			}
			if st.create && fm.hasDefault {
				d, _ := f.defaultRaw(ctx, env, vals)
				cur, prev := st.draft[fm.name], st.defaults[fm.name]
				if len(cur) == 0 || slices.Equal(cur, prev) {
					st.draft[fm.name] = d
				}
				st.defaults[fm.name] = d
				vals = st.values(env)
			}
		}
	}
}

// apply merges submitted values into the draft for the fields that are
// editable once the submitted values are taken into account; anything else
// submitted is dropped. Absent checkboxes mean unchecked. A change clears
// choices that left their options; a save keeps them so validation fails.
func (st *formState[T, ID]) apply(ctx context.Context, payload map[string][]string, clearStale bool) {
	merged := maps.Clone(st.draft)
	for k, v := range payload {
		if f, ok := st.rt.byName[k]; ok && f.meta().upload == nil {
			merged[k] = v
		}
	}
	saved := st.draft
	st.draft = merged
	vals := st.values(st.rt.env(false))
	st.draft = saved
	for _, f := range st.rt.r.fields {
		name := f.meta().name
		if st.mode(ctx, f, vals) != modeEditable || f.meta().upload != nil {
			continue
		}
		if raw, ok := payload[name]; ok {
			st.draft[name] = raw
			delete(st.notes, name)
		} else if listKind(f.meta().kind) {
			st.draft[name] = nil
		}
	}
	st.reconcile(ctx, clearStale)
}

func (st *formState[T, ID]) change(ctx context.Context, payload map[string][]string) {
	st.apply(ctx, payload, true)
}

// rejectedKeys lists submitted names that are not editable fields, judged
// with the submitted values, since VisibleWhen may depend on them.
func (st *formState[T, ID]) rejectedKeys(ctx context.Context, payload map[string][]string) []string {
	saved := st.draft
	st.draft = maps.Clone(saved)
	for k, v := range payload {
		if _, ok := st.rt.byName[k]; ok {
			st.draft[k] = v
		}
	}
	vals := st.values(st.rt.env(false))
	st.draft = saved
	var out []string
	for k := range payload {
		f, ok := st.rt.byName[k]
		if !ok || st.mode(ctx, f, vals) != modeEditable || f.meta().upload != nil {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// errRowGone means the row of an edit form is gone or left the subject's
// scope; authorize has set the form error.
var errRowGone = errors.New("admin: the row is gone")

func (st *formState[T, ID]) auditTarget() (verb, resource string) {
	if st.create {
		return "create", st.rt.m.kind
	}
	return "update", st.rt.m.kind + "/" + st.rt.formatID(st.id)
}

func (st *formState[T, ID]) deny(ctx context.Context, err error, meta map[string]any) error {
	verb, resource := st.auditTarget()
	meta["panel"] = st.rt.p.id
	st.rt.p.recordDenied(ctx, audit.Event{Action: "admin." + st.rt.m.kind + "." + verb, Resource: resource, Metadata: meta})
	return err
}

// authorize runs before every form event: the subject must still hold
// create, or update on the row as its scope and row policy see it now.
func (st *formState[T, ID]) authorize(ctx context.Context, event string) error {
	rt, p := st.rt, st.rt.p
	if st.create {
		if err := p.require(ctx, rt.perm("create"), nil); err != nil {
			return st.deny(ctx, err, map[string]any{"event": event})
		}
		return nil
	}
	_, row, err := rt.find(ctx, rt.formatID(st.id))
	if err != nil {
		if isNotFound(err) {
			st.formErr = "This " + strings.ToLower(rt.m.singular) + " no longer exists."
			// The scoped read cannot tell a deleted row from one that left the
			// subject's scope, so a refused save is audited either way.
			if event == "form.save" {
				return st.deny(ctx, errRowGone, map[string]any{"event": event, "reason": "not_found"})
			}
			return errRowGone
		}
		return err
	}
	if err := p.require(ctx, rt.perm("update"), row); err != nil {
		return st.deny(ctx, err, map[string]any{"event": event})
	}
	return nil
}

// save expects authorize to have passed for this event.
func (st *formState[T, ID]) save(ctx context.Context, payload map[string][]string) (string, error) {
	rt, p := st.rt, st.rt.p
	verb, resource := st.auditTarget()
	if bad := st.rejectedKeys(ctx, payload); len(bad) > 0 {
		st.formErr = "The form sent a field you cannot change. Reload the page and try again."
		return "", st.deny(ctx, errRejectedField, map[string]any{"rejected": bad})
	}
	st.apply(ctx, payload, false)

	env := rt.env(false)
	vals := st.values(env)
	var ch Changes
	errs := &FieldErrors{}
	for _, f := range rt.r.fields {
		fm := f.meta()
		if st.mode(ctx, f, vals) != modeEditable {
			continue
		}
		raw := st.draft[fm.name]
		v, null, err := f.decode(env, raw)
		if err != nil {
			errs.Add(fm.name, err.Error())
			continue
		}
		empty := len(raw) == 0 || strings.TrimSpace(strings.Join(raw, "")) == ""
		if st.create {
			if empty && !null && !listKind(fm.kind) {
				if fm.required {
					errs.Add(fm.name, "is required")
				}
				continue
			}
		}
		if err := f.check(ctx, v, null, vals); err != nil {
			errs.Add(fm.name, err.Error())
			continue
		}
		if !st.create {
			if ov, ok := f.rowValue(st.row); f.equal(v, null, ov, !ok) {
				continue
			}
		}
		if err := f.verifyChoice(ctx, v, null); err != nil {
			errs.Add(fm.name, err.Error())
			continue
		}
		ch.set(fm.name, changeValue{v: v, null: null, assign: f.assignment})
	}
	if st.parent != nil {
		f := rt.byName[st.parent.field]
		v, null, err := f.decode(env, []string{st.parent.value})
		if err != nil {
			errs.Add(st.parent.field, err.Error())
		} else {
			ch.set(st.parent.field, changeValue{v: v, null: null, assign: f.assignment})
		}
	}
	st.errs = errs.Fields()
	st.formErr, st.reload = "", ""
	if errs.Len() > 0 {
		st.formErr = "Check the highlighted fields."
		return "", nil
	}
	if !st.create && ch.Len() == 0 {
		return rt.rowPath(st.id) + "?n=unchanged", nil
	}
	ch.version = st.version

	meta := map[string]any{"panel": p.id, "changed": ch.Names()}
	before, after := map[string]any{}, map[string]any{}
	for _, name := range ch.Names() {
		f := rt.byName[name]
		if !f.meta().auditValues || f.meta().sensitive {
			continue
		}
		cv := ch.vals[name]
		after[name] = f.auditValue(cv.v, cv.null)
		if st.row != nil {
			ov, ok := f.rowValue(st.row)
			before[name] = f.auditValue(ov, !ok)
		}
	}
	if len(after) > 0 {
		meta["after"] = after
		if !st.create {
			meta["before"] = before
		}
	}
	ev := audit.Event{Action: "admin." + rt.m.kind + "." + verb, Resource: resource, Outcome: audit.Success, Metadata: meta}
	id := st.id
	kept, replaced := st.uploadChanges(ch)
	var released []string
	err := p.mutate(ctx, &ev, func(ctx context.Context) error {
		// Committing first means that without a transaction a failed write
		// leaks the upload rather than leaving a record without its object.
		if err := p.commitUploads(ctx, kept); err != nil {
			return err
		}
		if st.create {
			newID, err := rt.writer.Create(ctx, ch)
			if err != nil {
				return err
			}
			id = newID
			ev.Resource = rt.m.kind + "/" + rt.formatID(newID)
		} else if err := rt.writer.Update(ctx, st.id, ch); err != nil {
			return err
		}
		var err error
		released, err = p.releaseUploads(ctx, replaced)
		return err
	})
	if err != nil {
		st.mapSaveError(ctx, err)
		return "", nil
	}
	p.deleteReleased(ctx, released)
	notice := "updated"
	if st.create {
		notice = "created"
	}
	if st.parent != nil {
		return st.parent.back, nil
	}
	return rt.rowPath(id) + "?n=" + notice, nil
}

// uploadChanges lists the upload keys a save keeps and the ones it replaces.
func (st *formState[T, ID]) uploadChanges(ch Changes) (kept []uploadRef, replaced []string) {
	for _, name := range ch.Names() {
		f := st.rt.byName[name]
		if f.meta().upload == nil {
			continue
		}
		if cv := ch.vals[name]; !cv.null && cv.v.(string) != "" {
			kept = append(kept, uploadRef{field: name, key: cv.v.(string)})
		}
		if st.row != nil {
			if ov, ok := f.rowValue(st.row); ok && ov.(string) != "" {
				replaced = append(replaced, ov.(string))
			}
		}
	}
	return kept, replaced
}

func (st *formState[T, ID]) mapSaveError(ctx context.Context, err error) {
	rt := st.rt
	noun := strings.ToLower(rt.m.singular)
	var fe *FieldErrors
	switch {
	case errors.Is(err, errUploadLost):
		st.formErr = "An uploaded file expired before it was saved. Upload it again."
		for _, name := range uploadFields(err) {
			st.errs[name] = "Upload this file again."
			delete(st.tokens, name)
			st.draft[name] = nil
		}
	case errors.Is(err, ErrConflict):
		st.formErr = "This " + noun + " was changed by someone else after you opened it. Your edits were not saved; reload to see the latest version."
		st.reload = rt.rowPath(st.id) + "/edit"
	case errors.As(err, &fe):
		st.errs = fe.Fields()
		st.formErr = "Check the highlighted fields."
	case errors.Is(err, nock.ErrUniqueViolation):
		for _, f := range rt.r.fields {
			if f.meta().unique {
				st.errs[f.meta().name] = "is already taken"
				st.formErr = "Check the highlighted fields."
				return
			}
		}
		st.formErr = "A " + noun + " with these values already exists."
	case errors.Is(err, nock.ErrForeignKey):
		st.formErr = "This " + noun + " refers to a record that does not exist."
	case isNotFound(err):
		st.formErr = "This " + noun + " no longer exists."
	default:
		slog.ErrorContext(ctx, "admin: save failed", "resource", rt.m.slug, "err", err)
		st.formErr = "Could not save this " + noun + ". Try again."
	}
}

func (st *formState[T, ID]) data(ctx context.Context) views.FormData {
	rt := st.rt
	m := &rt.m
	d := views.FormData{Singular: m.singular, Error: st.formErr, ReloadURL: st.reload}
	if st.create {
		d.Title, d.SubmitLabel, d.CancelURL = "New "+m.singular, "Create "+m.singular, rt.basePath()
	} else {
		d.Title, d.SubmitLabel, d.CancelURL = "Edit "+m.singular, "Save changes", rt.rowPath(st.id)
		d.Subtitle = rt.r.title(st.row)
	}
	env := rt.env(false)
	vals := st.values(env)
	for _, f := range rt.r.fields {
		fm := f.meta()
		mode := st.mode(ctx, f, vals)
		if mode == modeHidden {
			continue
		}
		ff := views.FormField{
			Name: fm.name, ID: "f-" + fm.name, Label: fm.displayLabel(), Help: fm.help, Placeholder: fm.ph,
			Kind: fm.kind, Required: fm.required, Error: st.errs[fm.name], Note: st.notes[fm.name],
			Dep: rt.deps[fm.name], Rows: fm.rows,
		}
		if mode == modeLocked {
			ff.ReadOnly = true
			ff.Display = views.Cell{Kind: "text", Text: st.parent.value}
			if fm.target != nil {
				if trt, err := fm.target(rt.p); err == nil {
					if title, _, err := trt.titleOf(ctx, st.parent.value); err == nil {
						ff.Display.Text = title
					}
				}
			}
			d.Fields = append(d.Fields, ff)
			continue
		}
		if mode == modeReadOnly {
			ff.ReadOnly = true
			ff.Display = f.cell(ctx, rt.env(true), st.row)
			if ff.Display.Kind == "html" {
				ff.Display = views.Cell{Kind: "pre", Text: html.UnescapeString(first(f.formRaw(env, st.row)))}
			}
			d.Fields = append(d.Fields, ff)
			continue
		}
		raw := st.draft[fm.name]
		ff.Value, ff.Values = first(raw), raw
		switch fm.kind {
		case kindSelect, kindStatus, kindMultiSelect:
			opts, err := f.options(ctx, vals)
			if err != nil {
				ff.Note = "Choices could not be loaded."
			}
			for _, o := range opts {
				ff.Options = append(ff.Options, views.FormOption{Value: o.Value, Label: o.Label, Selected: slices.Contains(raw, o.Value), Disabled: o.disabled})
			}
		case kindToggle, kindBoolean:
			ff.Checked = first(raw) == "true"
		case kindTags:
			b, _ := json.Marshal(append([]string{}, raw...))
			ff.Value = string(b)
		case kindMoney:
			ff.Prefix, ff.Suffix = strings.TrimSpace(currencySymbol[fm.currency]), fm.currency
			if ff.Prefix == "" {
				ff.Prefix = fm.currency
				ff.Suffix = ""
			}
		case kindNumber:
			ff.InputMode, ff.Suffix = "numeric", fm.suffix
			if fm.float {
				ff.InputMode = "decimal"
			}
		case kindBelongsTo:
			ff.Combo = st.combos[fm.name]
			ff.Combo.Field, ff.Combo.Label, ff.Combo.Value = fm.name, ff.Label, ff.Value
			ff.Combo.Search, ff.Combo.Pick = "belongs.search", "belongs.pick"
			if ff.Value != "" {
				ff.Combo.Text = ff.Value
				if trt, err := fm.target(rt.p); err == nil {
					if title, _, err := trt.titleOf(ctx, ff.Value); err == nil {
						ff.Combo.Text = title
					}
				}
			}
		case kindFile, kindImage:
			ff.Upload = st.uploadBox(ctx, f, ff.Value)
		}
		d.Fields = append(d.Fields, ff)
	}
	return d
}

func (st *formState[T, ID]) preview(ctx context.Context, field, text string) (string, bool) {
	f, ok := st.rt.byName[field]
	if !ok || f.meta().kind != kindMarkdown || !st.rt.canSee(ctx, f) || len(text) > 1<<20 {
		return "", false
	}
	if md := st.rt.p.markdown; md != nil {
		if c, err := md(ctx, text); err == nil && c != nil {
			var buf bytes.Buffer
			if c.Render(ctx, &buf) == nil {
				return buf.String(), true
			}
		}
	}
	return `<p class="pre">` + html.EscapeString(text) + `</p>`, true
}

func (rt *resRT[T, ID]) targetListable(ctx context.Context, fm *fieldMeta) bool {
	trt, err := fm.target(rt.p)
	return err == nil && rt.p.can(ctx, rbac.Permission(trt.info().kind+":list"))
}

func (st *formState[T, ID]) uploadBox(ctx context.Context, f FieldDef[T], key string) views.UploadBox {
	fm := f.meta()
	if key == "" {
		return uploadBox(fm, "", "")
	}
	preview := ""
	if tok, ok := st.tokens[fm.name]; ok {
		preview = st.rt.p.prefix + "/_upload/" + tok
	} else if st.row != nil {
		env := st.rt.env(true)
		preview = env.fileURL(st.row, fm.name)
		if fm.kind == kindImage && env.thumbs {
			preview += "?thumb=1"
		}
	}
	return uploadBox(fm, path.Base(key), preview)
}

// editable returns the field name when the subject may edit it on this
// form now.
func (st *formState[T, ID]) editable(ctx context.Context, name string) (FieldDef[T], bool) {
	f, ok := st.rt.byName[name]
	if !ok {
		return nil, false
	}
	return f, st.mode(ctx, f, st.values(st.rt.env(false))) == modeEditable
}

func (st *formState[T, ID]) beginUpload(ctx context.Context, field, mt string, size int64) (uploadStart, error) {
	f, ok := st.editable(ctx, field)
	if !ok || f.meta().upload == nil {
		return uploadStart{}, errRejectedField
	}
	return st.rt.p.beginUpload(ctx, st.rt.m.slug, f.meta(), field, mt, size)
}

func (st *formState[T, ID]) finishUpload(ctx context.Context, field, token string) error {
	f, ok := st.editable(ctx, field)
	if !ok || f.meta().upload == nil {
		return errRejectedField
	}
	key, err := st.rt.p.finishUpload(ctx, st.rt.m.slug, f.meta(), token)
	if err != nil {
		return err
	}
	st.draft[field], st.tokens[field] = []string{key}, token
	delete(st.errs, field)
	return nil
}

func (st *formState[T, ID]) clearUpload(ctx context.Context, field string) error {
	f, ok := st.editable(ctx, field)
	if !ok || f.meta().upload == nil {
		return errRejectedField
	}
	st.draft[field] = nil
	delete(st.tokens, field)
	return nil
}

func (st *formState[T, ID]) search(ctx context.Context, field, q string) error {
	f, ok := st.editable(ctx, field)
	if !ok || f.meta().target == nil {
		return errRejectedField
	}
	trt, err := f.meta().target(st.rt.p)
	if err != nil {
		return err
	}
	items, err := comboItems(ctx, trt, q)
	if err != nil {
		return err
	}
	st.combos[field] = views.Combo{Query: q, Results: items}
	return nil
}

func (st *formState[T, ID]) pick(ctx context.Context, field, id string) error {
	f, ok := st.editable(ctx, field)
	if !ok || f.meta().target == nil {
		return errRejectedField
	}
	if err := f.verifyChoice(ctx, mustDecode(f, st.rt.env(false), id), id == ""); err != nil {
		st.errs[field] = err.Error()
		return nil
	}
	st.draft[field] = []string{id}
	delete(st.combos, field)
	delete(st.errs, field)
	st.reconcile(ctx, true)
	return nil
}

func mustDecode[T any](f FieldDef[T], env *renderEnv, raw string) any {
	v, _, _ := f.decode(env, []string{raw})
	return v
}
