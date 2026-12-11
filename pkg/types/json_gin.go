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
	"encoding/binary"
	"math"
	"slices"
)

// This file implements the tokenizer of GIN-style JSON indexes (see docs/design/2026-12-11-gin-index.md).
//
// A document is turned into a set of 64-bit tokens:
//   - a key token K(p) for every object member, where p is the sequence of object keys leading to the member;
//   - a value token V(p, v) for every scalar v (string, number, true/false, null) at path p.
//
// Array levels are transparent: an array element has the same path as the array. Numbers are normalized to float64
// because JSON INTEGER, UNSIGNED INTEGER and DOUBLE compare numerically with each other. Scalars of other types
// (date, time, opaque) have no value token.
//
// The tokens satisfy: ContainsBinaryJSON(t, c) implies JSONGinTokens(c) ⊆ JSONGinTokens(t). The index built on
// them is lossy (array transparency, number normalization and hash collisions add false positives), so callers
// must always re-check the original predicate.
//
// The token encoding is persisted in index data. It MUST NOT change; a new encoding needs a new version byte and
// a new builtin function.

const (
	jsonGinTokenVersion byte = 0x01
	jsonGinKindKey      byte = 'K'
	jsonGinKindValue    byte = 'V'

	fnv64Offset uint64 = 14695981039346656037
	fnv64Prime  uint64 = 1099511628211
)

type jsonGinHasher struct {
	h uint64
}

func newJSONGinHasher(kind byte, path []string) jsonGinHasher {
	g := jsonGinHasher{h: fnv64Offset}
	g.writeByte(jsonGinTokenVersion)
	g.writeByte(kind)
	var lenBuf [binary.MaxVarintLen64]byte
	for _, key := range path {
		n := binary.PutUvarint(lenBuf[:], uint64(len(key)))
		g.write(lenBuf[:n])
		g.writeString(key)
	}
	return g
}

func (g *jsonGinHasher) writeByte(b byte) {
	g.h ^= uint64(b)
	g.h *= fnv64Prime
}

func (g *jsonGinHasher) write(bs []byte) {
	for _, b := range bs {
		g.writeByte(b)
	}
}

func (g *jsonGinHasher) writeString(s string) {
	for i := 0; i < len(s); i++ {
		g.writeByte(s[i])
	}
}

func jsonGinKeyToken(path []string) uint64 {
	g := newJSONGinHasher(jsonGinKindKey, path)
	return g.h
}

// jsonGinValueToken returns the value token of a scalar at path, and false if the scalar has no value token.
func jsonGinValueToken(path []string, bj BinaryJSON) (uint64, bool) {
	var f float64
	switch bj.TypeCode {
	case JSONTypeCodeLiteral:
		g := newJSONGinHasher(jsonGinKindValue, path)
		switch bj.Value[0] {
		case JSONLiteralNil:
			g.writeByte('n')
		case JSONLiteralTrue:
			g.writeByte('t')
		case JSONLiteralFalse:
			g.writeByte('f')
		default:
			return 0, false
		}
		return g.h, true
	case JSONTypeCodeString:
		g := newJSONGinHasher(jsonGinKindValue, path)
		g.writeByte('s')
		g.write(bj.GetString())
		return g.h, true
	case JSONTypeCodeInt64:
		f = float64(bj.GetInt64())
	case JSONTypeCodeUint64:
		f = float64(bj.GetUint64())
	case JSONTypeCodeFloat64:
		f = bj.GetFloat64()
	default:
		// DATE, DATETIME, TIMESTAMP, TIME and OPAQUE values are not tokenized.
		return 0, false
	}
	if f == 0 {
		f = 0 // normalize -0 to +0
	}
	g := newJSONGinHasher(jsonGinKindValue, path)
	g.writeByte('d')
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(f))
	g.write(buf[:])
	return g.h, true
}

// JSONGinTokens returns the sorted, de-duplicated GIN tokens of a JSON document.
func JSONGinTokens(bj BinaryJSON) []uint64 {
	tokens := make([]uint64, 0, 8)
	path := make([]string, 0, 4)
	tokens = appendJSONGinTokens(tokens, path, bj)
	slices.Sort(tokens)
	return slices.Compact(tokens)
}

func appendJSONGinTokens(tokens []uint64, path []string, bj BinaryJSON) []uint64 {
	switch bj.TypeCode {
	case JSONTypeCodeObject:
		for i := range bj.GetElemCount() {
			memberPath := append(path, string(bj.objectGetKey(i)))
			tokens = append(tokens, jsonGinKeyToken(memberPath))
			tokens = appendJSONGinTokens(tokens, memberPath, bj.objectGetVal(i))
		}
	case JSONTypeCodeArray:
		for i := range bj.GetElemCount() {
			tokens = appendJSONGinTokens(tokens, path, bj.ArrayGetElem(i))
		}
	default:
		if t, ok := jsonGinValueToken(path, bj); ok {
			tokens = append(tokens, t)
		}
	}
	return tokens
}

// JSONGinRepresentativeToken returns one token that every document containing bj must have. Value tokens are
// preferred over key tokens because they are usually more selective. It returns false if bj has no token.
func JSONGinRepresentativeToken(bj BinaryJSON) (uint64, bool) {
	return jsonGinRepresentativeTokenAt(make([]string, 0, 4), bj)
}

// jsonGinRepresentativeTokenAt is like JSONGinRepresentativeToken, but for bj located at path.
func jsonGinRepresentativeTokenAt(path []string, bj BinaryJSON) (uint64, bool) {
	var keyToken uint64
	hasKeyToken := false
	var findValueToken func(path []string, v BinaryJSON) (uint64, bool)
	findValueToken = func(path []string, v BinaryJSON) (uint64, bool) {
		switch v.TypeCode {
		case JSONTypeCodeObject:
			for i := range v.GetElemCount() {
				memberPath := append(path, string(v.objectGetKey(i)))
				if !hasKeyToken {
					keyToken, hasKeyToken = jsonGinKeyToken(memberPath), true
				}
				if t, ok := findValueToken(memberPath, v.objectGetVal(i)); ok {
					return t, true
				}
			}
		case JSONTypeCodeArray:
			for i := range v.GetElemCount() {
				if t, ok := findValueToken(path, v.ArrayGetElem(i)); ok {
					return t, true
				}
			}
		default:
			return jsonGinValueToken(path, v)
		}
		return 0, false
	}
	if t, ok := findValueToken(path, bj); ok {
		return t, true
	}
	return keyToken, hasKeyToken
}

// JSONGinPathToken returns the key token that every document must have for the path to exist in it, as used by
// JSON_CONTAINS_PATH. Array selections are dropped because array levels are transparent in GIN paths. It returns
// false if the path contains a wildcard member or `**`, or has no object key (for example `$` or `$[0]`).
func JSONGinPathToken(pe JSONPathExpression) (uint64, bool) {
	keys := make([]string, 0, len(pe.legs))
	for _, leg := range pe.legs {
		switch leg.typ {
		case jsonPathLegKey:
			if leg.dotKey == "*" && pe.flags&jsonPathExpressionContainsAsterisk != 0 {
				// `.*` matches any member; `."*"` is indistinguishable here, so be conservative.
				return 0, false
			}
			keys = append(keys, leg.dotKey)
		case jsonPathLegArraySelection:
			// array levels are transparent.
		default:
			return 0, false
		}
	}
	if len(keys) == 0 {
		return 0, false
	}
	return jsonGinKeyToken(keys), true
}

// JSONGinOverlapTokens returns tokens such that every document d with JSON_OVERLAPS(d, bj) has at least one of
// them, i.e. the predicate can be served by a union of the token lookups. It returns false if no such non-empty
// set can be built (for example bj is an empty array, or one of its elements has no token).
func JSONGinOverlapTokens(bj BinaryJSON) ([]uint64, bool) {
	var tokens []uint64
	switch bj.TypeCode {
	case JSONTypeCodeArray:
		// d overlaps bj iff some element of bj equals d or an element of d, which implies d contains it.
		for i := range bj.GetElemCount() {
			t, ok := JSONGinRepresentativeToken(bj.ArrayGetElem(i))
			if !ok {
				return nil, false
			}
			tokens = append(tokens, t)
		}
	case JSONTypeCodeObject:
		// d overlaps bj iff d is an object sharing a member with bj, or an array containing an element equal to bj.
		// Both imply d contains {k: v} for some member of bj, and tokens({k: v}) ⊆ tokens(bj).
		for i := range bj.GetElemCount() {
			memberPath := []string{string(bj.objectGetKey(i))}
			t, ok := jsonGinRepresentativeTokenAt(memberPath, bj.objectGetVal(i))
			if !ok {
				t = jsonGinKeyToken(memberPath)
			}
			tokens = append(tokens, t)
		}
	default:
		t, ok := JSONGinRepresentativeToken(bj)
		if !ok {
			return nil, false
		}
		tokens = append(tokens, t)
	}
	if len(tokens) == 0 {
		return nil, false
	}
	slices.Sort(tokens)
	return slices.Compact(tokens), true
}
