// Package backupfilter carries the folders one copy or one restore must leave alone, from
// the plan that knows them to the engine that copies.
//
// They ride on the context, as backupprogress does, so the copy interfaces stay as they
// are. An engine that reads them says so with FiltersExcluded; the caller asks before it
// hands one a filter, because an engine that ignored it would copy what the owner left
// out, or, on a restore, delete it.
package backupfilter

import (
	"context"
	"strings"
)

type key struct{}

// With returns a context whose copy leaves out these folders. Each is relative to the
// folder on this host the call reads or writes, with forward slashes and no leading one.
func With(ctx context.Context, relative []string) context.Context {
	if len(relative) == 0 {
		return ctx
	}

	return context.WithValue(ctx, key{}, relative)
}

// From is the folders the context's copy leaves out.
func From(ctx context.Context) []string {
	relative, _ := ctx.Value(key{}).([]string)

	return relative
}

// Filterer is an engine, or a wrapper of one, that reads the folders on the context.
type Filterer interface {
	FiltersExcluded() bool
}

// Supported says whether x leaves out the folders on the context.
func Supported(x any) bool {
	filterer, ok := x.(Filterer)

	return ok && filterer.FiltersExcluded()
}

// Escape keeps a folder's name from being read as a pattern: restic and rclone both read
// `*`, `?` and `[` as globs, rclone `{` too, and a backslash escapes in both.
func Escape(name string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`, `{`, `\{`, `}`, `\}`).Replace(name)
}
