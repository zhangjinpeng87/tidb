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

package expression

import (
	"github.com/pingcap/tidb/pkg/parser/mysql"
	"github.com/pingcap/tidb/pkg/types"
	"github.com/pingcap/tidb/pkg/util/chunk"
)

var (
	_ functionClass = &tidbJSONGinTokensFunctionClass{}
	_ builtinFunc   = &builtinTiDBJSONGinTokensSig{}
)

// tidbJSONGinTokensFunctionClass implements TIDB_JSON_GIN_TOKENS(json), which returns the GIN index tokens of a
// JSON document as a JSON array of unsigned integers. GIN indexes are multi-valued indexes over
// CAST(TIDB_JSON_GIN_TOKENS(doc) AS UNSIGNED ARRAY). See types.JSONGinTokens for the tokenization.
//
// TIDB_JSON_GIN_TRGM_TOKENS(json) is the same, but returns the trigram tokens of GIN indexes built
// `WITH PARSER TRIGRAM`, see types.JSONGinTrigramTokens.
type tidbJSONGinTokensFunctionClass struct {
	baseFunctionClass
	tokenize func(types.BinaryJSON) []uint64
}

func (c *tidbJSONGinTokensFunctionClass) verifyArgs(ctx EvalContext, args []Expression) error {
	if err := c.baseFunctionClass.verifyArgs(args); err != nil {
		return err
	}
	// Only accept real JSON values. Implicitly converting strings or numbers would make the planner unable to
	// match predicates on the original column, and would make the index depend on the conversion rules.
	if tp := args[0].GetType(ctx); tp.EvalType() != types.ETJson && tp.GetType() != mysql.TypeNull {
		return ErrInvalidTypeForJSON.GenWithStackByArgs(1, c.funcName)
	}
	return nil
}

func (c *tidbJSONGinTokensFunctionClass) getFunction(ctx BuildContext, args []Expression) (builtinFunc, error) {
	if err := c.verifyArgs(ctx.GetEvalCtx(), args); err != nil {
		return nil, err
	}
	bf, err := newBaseBuiltinFuncWithTp(ctx, c.funcName, args, types.ETJson, types.ETJson)
	if err != nil {
		return nil, err
	}
	return &builtinTiDBJSONGinTokensSig{bf, c.tokenize}, nil
}

type builtinTiDBJSONGinTokensSig struct {
	baseBuiltinFunc
	// tokenize is a pure function, so it's safe to share across sessions.
	tokenize func(types.BinaryJSON) []uint64
	// NOTE: Any new fields added here must be thread-safe or immutable during execution,
	// as this expression may be shared across sessions.
	// If a field does not meet these requirements, set SafeToShareAcrossSession to false.
}

func (b *builtinTiDBJSONGinTokensSig) Clone() builtinFunc {
	newSig := &builtinTiDBJSONGinTokensSig{tokenize: b.tokenize}
	newSig.cloneFrom(&b.baseBuiltinFunc)
	return newSig
}

func (b *builtinTiDBJSONGinTokensSig) evalJSON(ctx EvalContext, row chunk.Row) (types.BinaryJSON, bool, error) {
	doc, isNull, err := b.args[0].EvalJSON(ctx, row)
	if isNull || err != nil {
		return types.BinaryJSON{}, isNull, err
	}
	tokens := b.tokenize(doc)
	elems := make([]any, 0, len(tokens))
	for _, t := range tokens {
		elems = append(elems, t)
	}
	return types.CreateBinaryJSON(elems), false, nil
}
