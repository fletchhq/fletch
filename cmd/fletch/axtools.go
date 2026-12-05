package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/router"
)

// urlForResult is the answer of the url_for tool.
type urlForResult struct {
	Name    string `json:"name"`
	Method  string `json:"method"`
	Pattern string `json:"pattern"`
	Host    string `json:"host,omitempty"`
	Path    string `json:"path"`
	// URL is absolute when Absolute is true, else the path alone.
	URL      string `json:"url"`
	Absolute bool   `json:"absolute"`
}

// urlFor builds a named route's URL with router.URL and router.AbsURL on
// a router holding only that route, as the app registered it.
func urlFor(ctx context.Context, stderr io.Writer, args json.RawMessage) (any, error) {
	var a struct {
		Name   string            `json:"name"`
		Params map[string]string `json:"params"`
		Base   string            `json:"base"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, badArgs(err)
	}
	if a.Name == "" {
		return nil, badArgs(errors.New("url_for needs a route name"))
	}
	app, err := loadApp(ctx, stderr)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(app.routes, func(r ax.RouteInfo) bool { return r.Name == a.Name })
	if i < 0 {
		var names []string
		for _, r := range app.routes {
			if r.Name != "" {
				names = append(names, r.Name)
			}
		}
		hint := "the app has no named routes; name one with router.WithName"
		if len(names) > 0 {
			hint = "named routes: " + strings.Join(names, ", ")
		}
		return nil, &ax.ToolError{Code: "unknown_route", Message: "no route is named " + a.Name, Hint: hint}
	}
	route := app.routes[i]
	base := a.Base
	if base == "" {
		base = devProxyURL(".")
	}
	return buildURL(route, a.Params, base)
}

func buildURL(route ax.RouteInfo, params map[string]string, base string) (res urlForResult, err error) {
	res = urlForResult{Name: route.Name, Method: route.Method, Pattern: route.Pattern, Host: route.Host}
	scheme := "https"
	var baseURL *url.URL
	if base != "" {
		if baseURL, err = url.Parse(base); err != nil || baseURL.Host == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
			return res, badArgs(fmt.Errorf("base %q is not an http(s) URL", base))
		}
		scheme = baseURL.Scheme
	}
	defer func() {
		if p := recover(); p != nil {
			err = &ax.ToolError{Code: "bad_route", Message: fmt.Sprint(p)}
		}
	}()
	rt := router.New(router.WithURLScheme(scheme))
	method := route.Method
	if method == "" || method == "*" {
		method = http.MethodGet
	}
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	hosted := route.Host != "" && route.Host != "*"
	if route.Host != "" {
		rt.Host(route.Host).Handle(method, route.Pattern, noop, router.WithName(route.Name))
	} else {
		rt.Handle(method, route.Pattern, noop, router.WithName(route.Name))
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var pairs []string
	for _, k := range keys {
		pairs = append(pairs, k, params[k])
	}
	toolErr := func(err error) error {
		return &ax.ToolError{Code: "bad_params", Message: err.Error(), Hint: "params must name every {param} of " + strings.TrimSpace(route.Host+" "+route.Pattern)}
	}
	if hosted {
		abs, err := rt.AbsURL(route.Name, pairs...)
		if err != nil {
			return res, toolErr(err)
		}
		u, _ := url.Parse(abs)
		res.Path, res.URL, res.Absolute = u.EscapedPath(), abs, true
		return res, nil
	}
	path, err := rt.URL(route.Name, pairs...)
	if err != nil {
		return res, toolErr(err)
	}
	res.Path, res.URL = path, path
	if baseURL != nil {
		res.URL = strings.TrimSuffix(baseURL.Scheme+"://"+baseURL.Host+baseURL.EscapedPath(), "/") + path
		res.Absolute = true
	}
	return res, nil
}

// devProxyURL is the URL of the fletch dev serving the app in dir, or "".
func devProxyURL(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, devInfoFile))
	if err != nil {
		return ""
	}
	var info devInfo
	if json.Unmarshal(b, &info) != nil {
		return ""
	}
	return info.Proxy
}

// dbConnections asks a running fletch dev for live pool stats and falls
// back to the app's inspect report.
func dbConnections(ctx context.Context, stderr io.Writer) (any, error) {
	if out, err := callDev(ctx, ".", "db_connections", json.RawMessage("{}")); err == nil {
		return out, nil
	}
	app, err := loadApp(ctx, stderr)
	if err != nil {
		return nil, err
	}
	return orEmpty(app.report.DBConnections), nil
}

func recordRule(args json.RawMessage) (any, error) {
	var r ax.Rule
	if err := json.Unmarshal(args, &r); err != nil {
		return nil, badArgs(err)
	}
	res, err := ax.RecordRule(".", r)
	if err != nil {
		return nil, badArgs(err)
	}
	return res, nil
}
