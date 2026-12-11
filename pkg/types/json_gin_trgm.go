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
	"slices"
)

// This file implements the trigram tokenizer of GIN indexes (`USING GIN WITH PARSER TRIGRAM`), which serves
// substring LIKE predicates on `doc->>'$.k1.k2'`. See docs/design/2026-12-11-gin-index.md.
//
// For every object member reachable from the root through objects only (member legs do not step into arrays), with
// key path p, the tokenizer takes the text that `JSON_UNQUOTE(JSON_EXTRACT(doc, p))` returns for it and emits a token
// T(p, g) for every 3-byte substring g of the text. If `doc->>p LIKE pattern` holds under a binary collation, every
// literal run of the pattern is a substring of that text, so the trigrams of the runs are tokens of the document.
//
// The text of a nested object includes all of its descendants, so the number of tokens grows with the depth of the
// document. Like the other GIN tokens, the encoding is persisted and MUST NOT change.

const jsonGinKindTrigram byte = 'T'

func jsonGinTrigramToken(path []string, trigram string) uint64 {
	g := newJSONGinHasher(jsonGinKindTrigram, path)
	g.writeString(trigram)
	return g.h
}

func appendJSONGinTrigramTokens(tokens []uint64, path []string, text string) []uint64 {
	for i := 0; i+3 <= len(text); i++ {
		tokens = append(tokens, jsonGinTrigramToken(path, text[i:i+3]))
	}
	return tokens
}

// JSONGinTrigramText returns the text of a JSON value as JSON_UNQUOTE returns it for the value, which is what the
// `->>` operator compares.
func JSONGinTrigramText(bj BinaryJSON) (string, error) {
	// JSON_UNQUOTE(JSON_EXTRACT(...)) converts the extracted JSON to its string form and then unquotes it.
	return UnquoteString(bj.String())
}

// JSONGinTrigramTokens returns the sorted, de-duplicated trigram GIN tokens of a JSON document.
func JSONGinTrigramTokens(bj BinaryJSON) []uint64 {
	tokens := make([]uint64, 0, 16)
	tokens = appendJSONGinTrigramTokensOfObject(tokens, make([]string, 0, 4), bj)
	slices.Sort(tokens)
	return slices.Compact(tokens)
}

func appendJSONGinTrigramTokensOfObject(tokens []uint64, path []string, bj BinaryJSON) []uint64 {
	if bj.TypeCode != JSONTypeCodeObject {
		return tokens
	}
	for i := range bj.GetElemCount() {
		memberPath := append(path, string(bj.objectGetKey(i)))
		val := bj.objectGetVal(i)
		if text, err := JSONGinTrigramText(val); err == nil {
			tokens = appendJSONGinTrigramTokens(tokens, memberPath, text)
		}
		tokens = appendJSONGinTrigramTokensOfObject(tokens, memberPath, val)
	}
	return tokens
}

// JSONGinTrigramPathKeys returns the keys of a path made of member legs only, such as `$.a."b c"`. Other paths
// (`$`, array selections, wildcards) are not served by the trigram index.
func JSONGinTrigramPathKeys(pe JSONPathExpression) ([]string, bool) {
	if len(pe.legs) == 0 || pe.flags.containsAnyAsterisk() || pe.flags.containsAnyRange() {
		return nil, false
	}
	keys := make([]string, 0, len(pe.legs))
	for _, leg := range pe.legs {
		if leg.typ != jsonPathLegKey {
			return nil, false
		}
		keys = append(keys, leg.dotKey)
	}
	return keys, true
}

// LikePatternLiteralRuns splits a LIKE pattern into its maximal runs of literal bytes, i.e. the parts between the
// `%` and `_` wildcards, with escapes resolved the same way as the LIKE implementation does.
func LikePatternLiteralRuns(pattern string, escape byte) []string {
	var runs []string
	cur := make([]byte, 0, len(pattern))
	flush := func() {
		if len(cur) > 0 {
			runs = append(runs, string(cur))
			cur = cur[:0]
		}
	}
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == escape:
			if i+1 < len(pattern) {
				i++
				cur = append(cur, pattern[i])
			} else {
				cur = append(cur, escape)
			}
		case c == '%' || c == '_':
			flush()
		default:
			cur = append(cur, c)
		}
	}
	flush()
	return runs
}

// JSONGinTrigramLikeTokens returns the tokens that every document must have for `doc->>path LIKE pattern` to hold
// under a binary collation. It returns false if the pattern has no literal run of at least 3 bytes.
func JSONGinTrigramLikeTokens(path []string, pattern string, escape byte) ([]uint64, bool) {
	var tokens []uint64
	for _, run := range LikePatternLiteralRuns(pattern, escape) {
		tokens = appendJSONGinTrigramTokens(tokens, path, run)
	}
	if len(tokens) == 0 {
		return nil, false
	}
	slices.Sort(tokens)
	return slices.Compact(tokens), true
}
