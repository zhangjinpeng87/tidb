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

package core

import (
	"strings"

	"github.com/pingcap/tidb/pkg/expression"
	"github.com/pingcap/tidb/pkg/meta/model"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/types"
	"github.com/pingcap/tidb/pkg/util/chunk"
	"github.com/pingcap/tidb/pkg/util/collate"
)

// A GIN index (see docs/design/2026-12-11-gin-index.md) is a multi-valued index whose array column is
// CAST(TIDB_JSON_GIN_TOKENS(x) AS UNSIGNED ARRAY). JSON predicates on x are served by looking up the tokens that
// every matching document must have:
//
//	JSON_CONTAINS(x, c), c MEMBER OF (x)        -> AND of tokens(c)
//	JSON_CONTAINS_PATH(x, 'all', p1, ...)       -> AND of key tokens of p1, ...
//	JSON_CONTAINS_PATH(x, 'one', p1, ...)       -> OR of key tokens of p1, ...
//	JSON_OVERLAPS(x, c), JSON_OVERLAPS(c, x)    -> OR of one token per element / member of c
//
// The tokens only describe a necessary condition, so a GIN index path never covers the predicate: the original
// predicate is always kept as a filter above the IndexMerge (see mvIndexRangeCoversJSONPredicates).

// ginIndexedExpr returns x if virtualExpr is CAST(TIDB_JSON_GIN_TOKENS(x) AS ... ARRAY) or
// CAST(TIDB_JSON_GIN_TRGM_TOKENS(x) AS ... ARRAY), i.e. the virtual column of a GIN index, and the name of the
// tokenizer function.
func ginIndexedExpr(virtualExpr expression.Expression) (indexedExpr expression.Expression, tokenizer string, ok bool) {
	inner, ok := unwrapJSONCast(virtualExpr)
	if !ok {
		return nil, "", false
	}
	sf, ok := inner.(*expression.ScalarFunction)
	if !ok || (sf.FuncName.L != ast.TiDBJSONGinTokens && sf.FuncName.L != ast.TiDBJSONGinTrgmTokens) {
		return nil, "", false
	}
	return sf.GetArgs()[0], sf.FuncName.L, true
}

// isGINIndex reports whether the multi-valued index is a GIN index.
func isGINIndex(tableInfo *model.TableInfo, idxInfo *model.IndexInfo) bool {
	if idxInfo == nil || !idxInfo.MVIndex {
		return false
	}
	colInfos := tableInfo.Cols()
	for _, idxCol := range idxInfo.Columns {
		colInfo := colInfos[idxCol.Offset]
		if !colInfo.FieldType.IsArray() {
			continue
		}
		expr := strings.ToLower(colInfo.GeneratedExprString)
		return strings.Contains(expr, ast.TiDBJSONGinTokens+"(") || strings.Contains(expr, ast.TiDBJSONGinTrgmTokens+"(")
	}
	return false
}

// ginTokens4Filter checks whether filter can be served by the GIN index on indexedExpr. If so, it returns the token
// constants (typed as tokenType) to look up and how to combine them: multiValuesANDOnMVColTp,
// multiValuesOROnMVColTp, or singleValueOnMVColTp when there is only one token.
func ginTokens4Filter(
	sctx expression.BuildContext,
	filter *expression.ScalarFunction,
	indexedExpr expression.Expression,
	tokenizer string,
	tokenType *types.FieldType,
	checkForSkipPlanCache bool,
) (tokenExprs []expression.Expression, filterTp int, ok bool) {
	evalCtx := sctx.GetEvalCtx()
	args := filter.GetArgs()
	var tokens []uint64
	if tokenizer == ast.TiDBJSONGinTrgmTokens {
		// The trigram tokenizer only serves `x->>'$.path' LIKE pattern`.
		if filter.FuncName.L != ast.Like {
			return nil, unspecifiedFilterTp, false
		}
		tokens, ok = ginTrigramTokens4Like(sctx, filter, indexedExpr, checkForSkipPlanCache)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		filterTp = multiValuesANDOnMVColTp
		return ginTokenExprs(tokens, filterTp, tokenType)
	}
	switch filter.FuncName.L {
	case ast.JSONContains: // json_contains(x, c)
		if len(args) != 2 || !args[0].Equal(evalCtx, indexedExpr) {
			return nil, unspecifiedFilterTp, false
		}
		c, ok := evalGINConstJSON(sctx, filter.FuncName.L, args[1], checkForSkipPlanCache)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		tokens = types.JSONGinTokens(c)
		filterTp = multiValuesANDOnMVColTp
	case ast.JSONMemberOf: // c member of (x): c equals x or an element of x, so x contains c.
		if !args[1].Equal(evalCtx, indexedExpr) {
			return nil, unspecifiedFilterTp, false
		}
		c, ok := evalGINConstJSON(sctx, filter.FuncName.L, args[0], checkForSkipPlanCache)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		tokens = types.JSONGinTokens(c)
		filterTp = multiValuesANDOnMVColTp
	case ast.JSONOverlaps: // json_overlaps(x, c) or json_overlaps(c, x)
		var constArg expression.Expression
		if args[0].Equal(evalCtx, indexedExpr) {
			constArg = args[1]
		} else if args[1].Equal(evalCtx, indexedExpr) {
			constArg = args[0]
		} else {
			return nil, unspecifiedFilterTp, false
		}
		c, ok := evalGINConstJSON(sctx, filter.FuncName.L, constArg, checkForSkipPlanCache)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		tokens, ok = types.JSONGinOverlapTokens(c)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		filterTp = multiValuesOROnMVColTp
	case ast.JSONContainsPath: // json_contains_path(x, 'one'|'all', p1, ...)
		if len(args) < 3 || !args[0].Equal(evalCtx, indexedExpr) {
			return nil, unspecifiedFilterTp, false
		}
		mode, ok := evalGINConstString(sctx, filter.FuncName.L, args[1], checkForSkipPlanCache)
		if !ok {
			return nil, unspecifiedFilterTp, false
		}
		switch strings.ToLower(mode) {
		case "all":
			filterTp = multiValuesANDOnMVColTp
		case "one":
			filterTp = multiValuesOROnMVColTp
		default:
			return nil, unspecifiedFilterTp, false
		}
		for _, arg := range args[2:] {
			pathStr, ok := evalGINConstString(sctx, filter.FuncName.L, arg, checkForSkipPlanCache)
			if !ok {
				return nil, unspecifiedFilterTp, false
			}
			pathExpr, err := types.ParseJSONPathExpr(pathStr)
			if err != nil {
				return nil, unspecifiedFilterTp, false
			}
			token, ok := types.JSONGinPathToken(pathExpr)
			if !ok {
				return nil, unspecifiedFilterTp, false
			}
			tokens = append(tokens, token)
		}
	default:
		return nil, unspecifiedFilterTp, false
	}
	if len(tokens) == 0 {
		// For example json_contains(x, '{}') is true for every object, but documents without tokens are not in
		// the index.
		return nil, unspecifiedFilterTp, false
	}
	return ginTokenExprs(tokens, filterTp, tokenType)
}

// ginTokenExprs converts tokens into constants to look up, and downgrades filterTp to singleValueOnMVColTp if there
// is only one token.
func ginTokenExprs(tokens []uint64, filterTp int, tokenType *types.FieldType) (tokenExprs []expression.Expression, _ int, ok bool) {
	if len(tokens) == 0 {
		return nil, unspecifiedFilterTp, false
	}
	seen := make(map[uint64]struct{}, len(tokens))
	for _, token := range tokens {
		if _, dup := seen[token]; dup {
			continue
		}
		seen[token] = struct{}{}
		tokenExprs = append(tokenExprs, &expression.Constant{Value: types.NewUintDatum(token), RetType: tokenType})
	}
	if len(tokenExprs) == 1 {
		filterTp = singleValueOnMVColTp
	}
	return tokenExprs, filterTp, true
}

// ginTrigramTokens4Like returns the trigram tokens for `JSON_UNQUOTE(JSON_EXTRACT(x, path)) LIKE pattern`, i.e.
// `x->>path LIKE pattern`, where x is the indexed expression and path is made of member legs only.
func ginTrigramTokens4Like(
	sctx expression.BuildContext,
	like *expression.ScalarFunction,
	indexedExpr expression.Expression,
	checkForSkipPlanCache bool,
) ([]uint64, bool) {
	evalCtx := sctx.GetEvalCtx()
	args := like.GetArgs()
	if len(args) != 3 {
		return nil, false
	}
	// Trigrams are matched byte by byte, so the comparison must be case and accent sensitive.
	if _, coll := like.CharsetAndCollation(); !collate.IsBinCollation(coll) {
		return nil, false
	}
	unquote, ok := args[0].(*expression.ScalarFunction)
	if !ok || unquote.FuncName.L != ast.JSONUnquote {
		return nil, false
	}
	extract, ok := unquote.GetArgs()[0].(*expression.ScalarFunction)
	// JSON_UNQUOTE takes a string, so the JSON argument is wrapped in a cast. The cast to string returns the same
	// text as JSONGinTrigramText.
	if ok && extract.FuncName.L == ast.Cast && extract.GetArgs()[0].GetType(evalCtx).EvalType() == types.ETJson {
		extract, ok = extract.GetArgs()[0].(*expression.ScalarFunction)
	}
	if !ok || extract.FuncName.L != ast.JSONExtract || len(extract.GetArgs()) != 2 ||
		!extract.GetArgs()[0].Equal(evalCtx, indexedExpr) {
		return nil, false
	}
	pathStr, ok := evalGINConstString(sctx, like.FuncName.L, extract.GetArgs()[1], checkForSkipPlanCache)
	if !ok {
		return nil, false
	}
	pathExpr, err := types.ParseJSONPathExpr(pathStr)
	if err != nil {
		return nil, false
	}
	path, ok := types.JSONGinTrigramPathKeys(pathExpr)
	if !ok {
		return nil, false
	}
	pattern, ok := evalGINConstString(sctx, like.FuncName.L, args[1], checkForSkipPlanCache)
	if !ok || !isGINConstArg(sctx, like.FuncName.L, args[2], checkForSkipPlanCache) {
		return nil, false
	}
	escape, isNull, err := args[2].EvalInt(evalCtx, chunk.Row{})
	if isNull || err != nil || escape < 0 || escape >= 0x80 {
		return nil, false
	}
	return types.JSONGinTrigramLikeTokens(path, pattern, byte(escape))
}

// isGINConstArg reports whether expr can be evaluated at plan time. It also marks the plan as not cacheable if the
// result may change between executions (for example it contains a parameter marker).
func isGINConstArg(sctx expression.BuildContext, funcName string, expr expression.Expression, checkForSkipPlanCache bool) bool {
	if len(expression.ExtractColumns(expr)) > 0 || len(expression.ExtractCorColumns(expr)) > 0 ||
		!expression.IsImmutableFunc(expr) {
		return false
	}
	if checkForSkipPlanCache && expression.MaybeOverOptimized4PlanCache(sctx, expr) {
		sctx.SetSkipPlanCache(funcName + " function with immutable parameters can affect index selection")
	}
	return true
}

func evalGINConstJSON(sctx expression.BuildContext, funcName string, expr expression.Expression, checkForSkipPlanCache bool) (types.BinaryJSON, bool) {
	if expr.GetType(sctx.GetEvalCtx()).EvalType() != types.ETJson || !isGINConstArg(sctx, funcName, expr, checkForSkipPlanCache) {
		return types.BinaryJSON{}, false
	}
	v, isNull, err := expr.EvalJSON(sctx.GetEvalCtx(), chunk.Row{})
	if isNull || err != nil {
		return types.BinaryJSON{}, false
	}
	return v, true
}

func evalGINConstString(sctx expression.BuildContext, funcName string, expr expression.Expression, checkForSkipPlanCache bool) (string, bool) {
	if expr.GetType(sctx.GetEvalCtx()).EvalType() != types.ETString || !isGINConstArg(sctx, funcName, expr, checkForSkipPlanCache) {
		return "", false
	}
	v, isNull, err := expr.EvalString(sctx.GetEvalCtx(), chunk.Row{})
	if isNull || err != nil {
		return "", false
	}
	return v, true
}
