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

//! Go `pkg/planner/core/indexmerge_gin.go`.
//!
//! A GIN index (see `docs/design/2026-12-11-gin-index.md`) is a
//! multi-valued index whose array column is
//! `CAST(TIDB_JSON_GIN_TOKENS(x) AS UNSIGNED ARRAY)`. JSON predicates on `x`
//! are served by looking up the tokens that every matching document must
//! have:
//!
//! ```text
//! JSON_CONTAINS(x, c), c MEMBER OF (x)        -> AND of tokens(c)
//! JSON_CONTAINS_PATH(x, 'all', p1, ...)       -> AND of key tokens of p1, ...
//! JSON_CONTAINS_PATH(x, 'one', p1, ...)       -> OR of key tokens of p1, ...
//! JSON_OVERLAPS(x, c), JSON_OVERLAPS(c, x)    -> OR of one token per element / member of c
//! ```
//!
//! The tokens only describe a necessary condition, so a GIN index path never
//! covers the predicate: the original predicate is always kept as a filter
//! above the IndexMerge (see `mv_index_range_covers_json_predicates`).

use tidb_datatype::{Datum, EvalType, FieldType};
use tidb_expr::column::Column;
use tidb_expr::expression::Expression;
use tidb_expr::scalar_function::ScalarFunction;
use tidb_ranger::points::ExpressionEvaluator;

use super::mv_index::AccessFilterType;

/// Go `ast.TiDBJSONGinTokens`.
const TIDB_JSON_GIN_TOKENS: &str = "tidb_json_gin_tokens";

/// The JSON functions a GIN index can serve.
pub(crate) const GIN_FUNCTIONS: [&str; 4] = [
    "json_contains",
    "json_memberof",
    "json_overlaps",
    "json_contains_path",
];

/// Go `ginIndexedExpr`: `x` if `virtual_expr` is
/// `CAST(TIDB_JSON_GIN_TOKENS(x) AS ... ARRAY)`, i.e. the virtual column of a
/// GIN index.
pub(crate) fn gin_indexed_expr(virtual_expr: &Expression) -> Option<&Expression> {
    let Expression::ScalarFunction(cast) = virtual_expr else {
        return None;
    };
    if !cast.is_cast() || cast.get_static_type()?.eval_type() != EvalType::Json {
        return None;
    }
    let Some(Expression::ScalarFunction(tokens)) = cast.args.first() else {
        return None;
    };
    if tokens.func_name.lowercase() != TIDB_JSON_GIN_TOKENS {
        return None;
    }
    tokens.args.first()
}

/// The indexed expression if `column` is the virtual column of a GIN index.
pub(crate) fn gin_indexed_expr_of_column(column: &Column) -> Option<&Expression> {
    column.virtual_expr.as_deref().and_then(gin_indexed_expr)
}

/// Go `isGINIndex`: whether the multi-valued index is a GIN index.
pub(crate) fn is_gin_index(
    table_info: Option<&tidb_model::GoShared<tidb_model::TableInfo>>,
    index: &tidb_model::GoShared<tidb_model::IndexInfo>,
) -> bool {
    let Some(table_info) = table_info else {
        return false;
    };
    if !index.read().mv_index {
        return false;
    }
    let col_infos = table_info.read().cols();
    for key in index.read().columns.iter_deref() {
        let Some(col_info) = col_infos.get(key.read().offset as usize) else {
            return false;
        };
        let col_info = col_info.read();
        if !col_info.field_type.is_array() {
            continue;
        }
        return col_info
            .generated_expr_string
            .to_lowercase()
            .contains(&format!("{TIDB_JSON_GIN_TOKENS}("));
    }
    false
}

/// Go `ginTokens4Filter`: whether `filter` can be served by the GIN index on
/// `indexed_expr`. If so, the token constants (typed as `token_type`) to
/// look up and how to combine them: `MultiValuesAndOnMvCol`,
/// `MultiValuesOrOnMvCol`, or `SingleValueOnMvCol` when there is only one
/// token.
pub(crate) fn gin_tokens_4_filter(
    evaluate: &ExpressionEvaluator<'_>,
    filter: &ScalarFunction,
    indexed_expr: &Expression,
    token_type: &FieldType,
) -> Option<(Vec<Expression>, AccessFilterType)> {
    let args = &filter.args;
    let (tokens, mut filter_type) = match filter.func_name.lowercase() {
        // json_contains(x, c)
        "json_contains" => {
            let [document, candidate] = args.as_slice() else {
                return None;
            };
            if !document.equal(indexed_expr) {
                return None;
            }
            let candidate = eval_gin_const_json(evaluate, candidate)?;
            let tokens = tidb_datatype::json_gin_tokens(&candidate).ok()?;
            (tokens, AccessFilterType::MultiValuesAndOnMvCol)
        }
        // c member of (x): c equals x or an element of x, so x contains c.
        "json_memberof" => {
            if !args.get(1)?.equal(indexed_expr) {
                return None;
            }
            let candidate = eval_gin_const_json(evaluate, args.first()?)?;
            let tokens = tidb_datatype::json_gin_tokens(&candidate).ok()?;
            (tokens, AccessFilterType::MultiValuesAndOnMvCol)
        }
        // json_overlaps(x, c) or json_overlaps(c, x)
        "json_overlaps" => {
            let [left, right] = args.as_slice() else {
                return None;
            };
            let constant = if left.equal(indexed_expr) {
                right
            } else if right.equal(indexed_expr) {
                left
            } else {
                return None;
            };
            let candidate = eval_gin_const_json(evaluate, constant)?;
            let tokens = tidb_datatype::json_gin_overlap_tokens(&candidate).ok()??;
            (tokens, AccessFilterType::MultiValuesOrOnMvCol)
        }
        // json_contains_path(x, 'one'|'all', p1, ...)
        "json_contains_path" => {
            if args.len() < 3 || !args[0].equal(indexed_expr) {
                return None;
            }
            let mode = eval_gin_const_string(evaluate, &args[1])?;
            let filter_type = if mode.eq_ignore_ascii_case("all") {
                AccessFilterType::MultiValuesAndOnMvCol
            } else if mode.eq_ignore_ascii_case("one") {
                AccessFilterType::MultiValuesOrOnMvCol
            } else {
                return None;
            };
            let mut tokens = Vec::with_capacity(args.len() - 2);
            for arg in &args[2..] {
                let path = eval_gin_const_string(evaluate, arg)?;
                let path = tidb_datatype::parse_json_path_expr(&path).ok()?;
                tokens.push(tidb_datatype::json_gin_path_token(&path)?);
            }
            (tokens, filter_type)
        }
        _ => return None,
    };
    // For example json_contains(x, '{}') is true for every object, but
    // documents without tokens are not in the index.
    if tokens.is_empty() {
        return None;
    }
    let mut seen = std::collections::HashSet::with_capacity(tokens.len());
    let token_exprs: Vec<Expression> = tokens
        .into_iter()
        .filter(|token| seen.insert(*token))
        .map(|token| {
            Expression::Constant(tidb_expr::constant::Constant::new(
                Datum::UInt(token),
                token_type.clone(),
            ))
        })
        .collect();
    if token_exprs.len() == 1 {
        filter_type = AccessFilterType::SingleValueOnMvCol;
    }
    Some((token_exprs, filter_type))
}

/// Go `isGINConstArg`: whether `expr` can be evaluated at plan time.
fn is_gin_const_arg(expr: &Expression) -> bool {
    tidb_expr::expr_util::extract::extract_columns_and_cor_columns_from_expressions(
        Vec::new(),
        std::slice::from_ref(expr),
    )
    .is_empty()
        && tidb_expr::expr_util::predicates::is_immutable_func(expr)
}

/// Go `evalGINConstJSON`.
fn eval_gin_const_json(
    evaluate: &ExpressionEvaluator<'_>,
    expr: &Expression,
) -> Option<tidb_datatype::BinaryJSON> {
    if expr.static_type()?.eval_type() != EvalType::Json || !is_gin_const_arg(expr) {
        return None;
    }
    match evaluate.eval(expr) {
        Ok(Datum::Json(json)) => Some(json),
        _ => None,
    }
}

/// Go `evalGINConstString`.
fn eval_gin_const_string(evaluate: &ExpressionEvaluator<'_>, expr: &Expression) -> Option<String> {
    if expr.static_type()?.eval_type() != EvalType::String || !is_gin_const_arg(expr) {
        return None;
    }
    match evaluate.eval(expr) {
        Ok(Datum::String(value)) => Some(String::from_utf8_lossy(value.bytes()).into_owned()),
        Ok(Datum::Bytes(value)) => Some(String::from_utf8_lossy(&value).into_owned()),
        _ => None,
    }
}
