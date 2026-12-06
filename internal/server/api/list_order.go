package api

import (
	"context"
	"slices"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

func nameOrder(ctx context.Context, locale string) *collate.Collator {
	tag := language.Make(string(i18n.FromContext(ctx)))
	if requested, err := language.Parse(locale); err == nil {
		tag = requested
	}
	return collate.New(tag)
}

// orderItems 保留默认顺序；自定义时，未排过的项目在最前，未排过的节点、分组在最后。
func orderItems[T any](list []T, ids []string, id func(T) string, freshFirst bool) {
	positions := make(map[string]int, len(ids))
	for i, v := range ids {
		positions[v] = i + 1
	}
	slices.SortStableFunc(list, func(a, b T) int {
		x, y := positions[id(a)], positions[id(b)]
		if !freshFirst {
			if x == 0 {
				x = len(ids) + 1
			}
			if y == 0 {
				y = len(ids) + 1
			}
		}
		return x - y
	})
}

func listGroups[T any](ctx context.Context, locale string, list []T, group func(T) string, custom bool, saved []string) []string {
	groups := []string{}
	seen := map[string]bool{}
	for _, v := range list {
		if g := group(v); g != "" && !seen[g] {
			groups = append(groups, g)
			seen[g] = true
		}
	}
	c := nameOrder(ctx, locale)
	slices.SortStableFunc(groups, c.CompareString)
	if custom {
		orderItems(groups, saved, func(s string) string { return s }, false)
	}
	return groups
}
