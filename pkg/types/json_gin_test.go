// Copyright 2026 PingCAP, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package types

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func mustParseJSON(t *testing.T, s string) BinaryJSON {
	bj, err := ParseBinaryJSONFromString(s)
	require.NoError(t, err)
	return bj
}

func TestJSONGinTokens(t *testing.T) {
	tokens := func(s string) []uint64 { return JSONGinTokens(mustParseJSON(t, s)) }

	// The token encoding is persisted in index data, so it must never change.
	require.Equal(t, []uint64{jsonGinKeyToken([]string{"a"})}, tokens(`{"a": {}}`))
	v, ok := jsonGinValueToken(nil, mustParseJSON(t, `1`))
	require.True(t, ok)
	require.Equal(t, uint64(0x1363decfde3b89f1), v)
	require.Equal(t, uint64(0x3b195a892ea95920), jsonGinKeyToken([]string{"a", "b"}))

	// Structure: key tokens for every member and value tokens for every scalar, arrays are transparent.
	expected := []uint64{
		jsonGinKeyToken([]string{"a"}),
		jsonGinKeyToken([]string{"a", "b"}),
		jsonGinKeyToken([]string{"tags"}),
	}
	for _, p := range []struct {
		path []string
		v    string
	}{{[]string{"a", "b"}, `1`}, {[]string{"tags"}, `"x"`}, {[]string{"tags"}, `"y"`}} {
		tk, ok := jsonGinValueToken(p.path, mustParseJSON(t, p.v))
		require.True(t, ok)
		expected = append(expected, tk)
	}
	slices.Sort(expected)
	require.Equal(t, expected, tokens(`{"a": {"b": 1}, "tags": ["x", ["y"], "x"]}`))

	// Empty documents have no tokens.
	require.Empty(t, tokens(`{}`))
	require.Empty(t, tokens(`[]`))
	require.Empty(t, tokens(`[[], {}]`))

	// Numbers are normalized: 1, 1.0 and -0/0 have the same token.
	require.Equal(t, tokens(`1`), tokens(`1.0`))
	require.Equal(t, tokens(`18446744073709551615`), tokens(`1.8446744073709552e19`))
	require.Equal(t, tokens(`-0.0`), tokens(`0`))
	// Different types and paths have different tokens.
	require.NotEqual(t, tokens(`1`), tokens(`"1"`))
	require.NotEqual(t, tokens(`true`), tokens(`1`))
	require.NotEqual(t, tokens(`null`), tokens(`false`))
	require.NotEqual(t, tokens(`{"a": 1}`), tokens(`{"b": 1}`))
	// Key boundaries are encoded: {"ab": {"c": 1}} differs from {"a": {"bc": 1}}.
	require.NotEqual(t, tokens(`{"ab": {"c": 1}}`), tokens(`{"a": {"bc": 1}}`))

	// Scalars of other types only have key tokens.
	date := CreateBinaryJSON(map[string]any{"d": NewTime(FromDate(2020, 1, 1, 0, 0, 0, 0), 10 /*TypeDate*/, 0)})
	require.Equal(t, []uint64{jsonGinKeyToken([]string{"d"})}, JSONGinTokens(date))
}

func TestJSONGinPathToken(t *testing.T) {
	pathToken := func(s string) (uint64, bool) {
		pe, err := ParseJSONPathExpr(s)
		require.NoError(t, err)
		return JSONGinPathToken(pe)
	}
	tk, ok := pathToken(`$.a.b`)
	require.True(t, ok)
	require.Equal(t, jsonGinKeyToken([]string{"a", "b"}), tk)
	for _, p := range []string{`$.a[0].b`, `$[*].a.b`, `$.a[1 to 3].b`, `$.a[last].b`, `$."a".b`} {
		tk2, ok := pathToken(p)
		require.True(t, ok, p)
		require.Equal(t, tk, tk2, p)
	}
	for _, p := range []string{`$`, `$[0]`, `$.*`, `$.a.*`, `$**.a`, `$.a**.b`} {
		_, ok := pathToken(p)
		require.False(t, ok, p)
	}
}

func randomGinJSON(r *rand.Rand, depth int) any {
	keys := []string{"a", "b", "c"}
	switch n := r.Intn(10); {
	case depth > 0 && n < 3:
		m := make(map[string]any)
		for range r.Intn(3) {
			m[keys[r.Intn(len(keys))]] = randomGinJSON(r, depth-1)
		}
		return m
	case depth > 0 && n < 5:
		arr := make([]any, 0, 3)
		for range r.Intn(3) {
			arr = append(arr, randomGinJSON(r, depth-1))
		}
		return arr
	default:
		scalars := []any{int64(1), int64(2), uint64(2), float64(1), float64(2.5), "x", "y", true, false, nil}
		return scalars[r.Intn(len(scalars))]
	}
}

// subDocument returns a random document contained in v, so that containment tests are not always negative.
func subDocument(r *rand.Rand, v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any)
		for k, val := range x {
			if r.Intn(2) == 0 {
				m[k] = subDocument(r, val)
			}
		}
		return m
	case []any:
		if len(x) > 0 && r.Intn(3) == 0 {
			// a non-array candidate contained in one element
			return subDocument(r, x[r.Intn(len(x))])
		}
		arr := make([]any, 0, len(x))
		for _, val := range x {
			if r.Intn(2) == 0 {
				arr = append(arr, subDocument(r, val))
			}
		}
		return arr
	default:
		return v
	}
}

func isSubset(sub, super []uint64) bool {
	for _, t := range sub {
		if _, found := slices.BinarySearch(super, t); !found {
			return false
		}
	}
	return true
}

func TestJSONGinTokensSoundness(t *testing.T) {
	r := rand.New(rand.NewSource(20261211))
	var containsCnt, overlapsCnt, pathCnt int
	paths := []string{`$.a`, `$.b`, `$.a.b`, `$.a[0].c`, `$[0].b`, `$.c.a.b`, `$[*].a`}
	for range 20000 {
		docGo := randomGinJSON(r, 4)
		doc := CreateBinaryJSON(docGo)
		docTokens := JSONGinTokens(doc)
		require.True(t, slices.IsSorted(docTokens))

		var candGo any
		if r.Intn(2) == 0 {
			candGo = subDocument(r, docGo)
		} else {
			candGo = randomGinJSON(r, 3)
		}
		cand := CreateBinaryJSON(candGo)

		// JSON_CONTAINS(doc, cand) and cand MEMBER OF (doc) imply tokens(cand) ⊆ tokens(doc).
		if ContainsBinaryJSON(doc, cand) {
			containsCnt++
			require.True(t, isSubset(JSONGinTokens(cand), docTokens), "doc: %s, candidate: %s", doc, cand)
		}
		// JSON_OVERLAPS(doc, cand) implies doc has one of the overlap tokens.
		if OverlapsBinaryJSON(doc, cand) {
			overlapTokens, ok := JSONGinOverlapTokens(cand)
			if ok {
				overlapsCnt++
				found := false
				for _, tk := range overlapTokens {
					if _, ok := slices.BinarySearch(docTokens, tk); ok {
						found = true
						break
					}
				}
				require.True(t, found, "doc: %s, candidate: %s", doc, cand)
			}
		}
		// JSON_CONTAINS_PATH(doc, 'one', path) implies the key token of the path.
		for _, p := range paths {
			pe, err := ParseJSONPathExpr(p)
			require.NoError(t, err)
			if _, found := doc.Extract([]JSONPathExpression{pe}); found {
				pathCnt++
				tk, ok := JSONGinPathToken(pe)
				require.True(t, ok)
				require.True(t, isSubset([]uint64{tk}, docTokens), "doc: %s, path: %s", doc, p)
			}
		}
	}
	// Make sure the positive cases are well covered.
	require.Greater(t, containsCnt, 5000)
	require.Greater(t, overlapsCnt, 500)
	require.Greater(t, pathCnt, 2000)
}
