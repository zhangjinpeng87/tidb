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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLikePatternLiteralRuns(t *testing.T) {
	for _, c := range []struct {
		pattern string
		escape  byte
		runs    []string
	}{
		{"%abc%", '\\', []string{"abc"}},
		{"ab_cd%ef", '\\', []string{"ab", "cd", "ef"}},
		{`a\%b\_c%`, '\\', []string{"a%b_c"}},
		{`abc\`, '\\', []string{`abc\`}},
		{"a|%bc%", '|', []string{"a%bc"}},
		{"%%__", '\\', nil},
		{"", '\\', nil},
		{"中文字%", '\\', []string{"中文字"}},
	} {
		require.Equal(t, c.runs, LikePatternLiteralRuns(c.pattern, c.escape), c.pattern)
	}
}

func TestJSONGinTrigramTokens(t *testing.T) {
	doc := mustParseJSON(t, `{"name": "Alice", "n": 12345, "tags": ["red", "blue"], "o": {"k": "xyz"}, "s": "ab"}`)
	tokens := JSONGinTrigramTokens(doc)
	require.True(t, slices.IsSorted(tokens))
	has := func(path []string, trigram string) bool {
		_, found := slices.BinarySearch(tokens, jsonGinTrigramToken(path, trigram))
		return found
	}
	// strings are unquoted, other values use their JSON text, as `->>` does.
	require.True(t, has([]string{"name"}, "Ali"))
	require.True(t, has([]string{"name"}, "ice"))
	require.False(t, has([]string{"name"}, "ali"))
	require.False(t, has([]string{"name"}, `"Al`))
	require.True(t, has([]string{"n"}, "234"))
	require.True(t, has([]string{"tags"}, `["r`))
	require.True(t, has([]string{"tags"}, "blu"))
	require.True(t, has([]string{"o"}, `"k"`))
	require.True(t, has([]string{"o", "k"}, "xyz"))
	// array elements are not reachable with member legs.
	require.False(t, has([]string{"tags", "red"}, "red"))
	// strings shorter than 3 bytes have no trigram.
	require.Empty(t, JSONGinTrigramTokens(mustParseJSON(t, `{"s": "ab"}`)))
	require.Empty(t, JSONGinTrigramTokens(mustParseJSON(t, `["abc"]`)))

	likeTokens, ok := JSONGinTrigramLikeTokens([]string{"name"}, "%lic_%", '\\')
	require.True(t, ok)
	require.Equal(t, []uint64{jsonGinTrigramToken([]string{"name"}, "lic")}, likeTokens)
	_, ok = JSONGinTrigramLikeTokens([]string{"name"}, "%li%ce%", '\\')
	require.False(t, ok)

	pathKeys := func(s string) ([]string, bool) {
		pe, err := ParseJSONPathExpr(s)
		require.NoError(t, err)
		return JSONGinTrigramPathKeys(pe)
	}
	keys, ok := pathKeys(`$.a."b c"`)
	require.True(t, ok)
	require.Equal(t, []string{"a", "b c"}, keys)
	for _, p := range []string{`$`, `$[0]`, `$.a[0]`, `$.*`, `$**.a`} {
		_, ok := pathKeys(p)
		require.False(t, ok, p)
	}
}

func TestJSONGinTrigramTokensSoundness(t *testing.T) {
	r := rand.New(rand.NewSource(20261211))
	alphabet := []string{"a", "b", "c", "A", "中", " ", `"`, `\`}
	randomString := func() string {
		var sb strings.Builder
		for range r.Intn(8) {
			sb.WriteString(alphabet[r.Intn(len(alphabet))])
		}
		return sb.String()
	}
	var randomDoc func(depth int) any
	randomDoc = func(depth int) any {
		switch n := r.Intn(10); {
		case depth > 0 && n < 4:
			m := make(map[string]any)
			for range r.Intn(3) {
				m[[]string{"a", "b", "c"}[r.Intn(3)]] = randomDoc(depth - 1)
			}
			return m
		case depth > 0 && n < 5:
			return []any{randomDoc(depth - 1), randomDoc(depth - 1)}
		case n < 8:
			return randomString()
		default:
			return []any{int64(12345), 1.5, true, nil}[r.Intn(4)]
		}
	}
	paths := []string{`$.a`, `$.b`, `$.a.b`, `$.a.c`, `$.c.a.b`}
	checked := 0
	for range 5000 {
		doc := CreateBinaryJSON(randomDoc(4))
		tokens := JSONGinTrigramTokens(doc)
		for _, p := range paths {
			pe, err := ParseJSONPathExpr(p)
			require.NoError(t, err)
			v, found := doc.Extract([]JSONPathExpression{pe})
			if !found {
				continue
			}
			text, err := JSONGinTrigramText(v)
			require.NoError(t, err)
			keys, ok := JSONGinTrigramPathKeys(pe)
			require.True(t, ok)
			// every substring of the text, used as `%substring%`, must only need tokens of the document.
			for i := 0; i < len(text); i++ {
				for j := i + 3; j <= len(text) && j <= i+6; j++ {
					sub := text[i:j]
					if strings.ContainsAny(sub, `%_\`) {
						continue
					}
					likeTokens, ok := JSONGinTrigramLikeTokens(keys, "%"+sub+"%", '\\')
					require.True(t, ok)
					require.True(t, isSubset(likeTokens, tokens), "doc: %s, path: %s, sub: %q", doc, p, sub)
					checked++
				}
			}
		}
	}
	require.Greater(t, checked, 10000)
}
