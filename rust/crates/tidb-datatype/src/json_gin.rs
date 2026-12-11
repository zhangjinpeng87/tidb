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

//! The tokenizer of GIN-style JSON indexes (Go `pkg/types/json_gin.go`, see
//! `docs/design/2026-12-11-gin-index.md`).
//!
//! A document is turned into a set of 64-bit tokens:
//! - a key token `K(p)` for every object member, where `p` is the sequence
//!   of object keys leading to the member;
//! - a value token `V(p, v)` for every scalar `v` (string, number,
//!   true/false, null) at path `p`.
//!
//! Array levels are transparent: an array element has the same path as the
//! array. Numbers are normalized to `f64` because JSON INTEGER, UNSIGNED
//! INTEGER and DOUBLE compare numerically with each other. Scalars of other
//! types (date, time, opaque) have no value token.
//!
//! The tokens satisfy: `contains_binary_json(t, c)` implies
//! `json_gin_tokens(c) ⊆ json_gin_tokens(t)`. The index built on them is
//! lossy (array transparency, number normalization and hash collisions add
//! false positives), so callers must always re-check the original predicate.
//!
//! The token encoding is persisted in index data. It MUST NOT change; a new
//! encoding needs a new version byte and a new builtin function.

use crate::binary_json::{
    BinaryJSON, BinaryJSONError, BinaryJSONRef, BinaryJSONValue, JSON_LITERAL_FALSE,
    JSON_LITERAL_NULL, JSON_LITERAL_TRUE, JSON_TYPE_CODE_ARRAY, JSON_TYPE_CODE_FLOAT64,
    JSON_TYPE_CODE_INT64, JSON_TYPE_CODE_LITERAL, JSON_TYPE_CODE_OBJECT, JSON_TYPE_CODE_STRING,
    JSON_TYPE_CODE_UINT64,
};
use crate::json_path::{JSONPathExpression, JSONPathLeg};

const JSON_GIN_TOKEN_VERSION: u8 = 0x01;
const JSON_GIN_KIND_KEY: u8 = b'K';
const JSON_GIN_KIND_VALUE: u8 = b'V';

const FNV64_OFFSET: u64 = 14_695_981_039_346_656_037;
const FNV64_PRIME: u64 = 1_099_511_628_211;

/// Go `jsonGinHasher`: FNV-1a 64 over the token's encoding.
struct JsonGinHasher(u64);

impl JsonGinHasher {
    /// Go `newJSONGinHasher`: the version byte, the kind and the
    /// length-prefixed path keys.
    fn new<K: AsRef<[u8]>>(kind: u8, path: &[K]) -> Self {
        let mut hasher = Self(FNV64_OFFSET);
        hasher.write_byte(JSON_GIN_TOKEN_VERSION);
        hasher.write_byte(kind);
        for key in path {
            let key = key.as_ref();
            hasher.write_uvarint(key.len() as u64);
            hasher.write(key);
        }
        hasher
    }

    fn write_byte(&mut self, byte: u8) {
        self.0 ^= u64::from(byte);
        self.0 = self.0.wrapping_mul(FNV64_PRIME);
    }

    fn write(&mut self, bytes: &[u8]) {
        for &byte in bytes {
            self.write_byte(byte);
        }
    }

    /// Go `binary.PutUvarint`.
    fn write_uvarint(&mut self, mut value: u64) {
        while value >= 0x80 {
            self.write_byte(value as u8 | 0x80);
            value >>= 7;
        }
        self.write_byte(value as u8);
    }
}

/// Go `jsonGinKeyToken`.
fn json_gin_key_token<K: AsRef<[u8]>>(path: &[K]) -> u64 {
    JsonGinHasher::new(JSON_GIN_KIND_KEY, path).0
}

fn read_u64_le(value: &[u8]) -> Result<u64, BinaryJSONError> {
    value
        .get(..8)
        .and_then(|bytes| bytes.try_into().ok())
        .map(u64::from_le_bytes)
        .ok_or(BinaryJSONError::InvalidBinary)
}

/// Go `jsonGinValueToken`: the value token of a scalar at `path`, `None` if
/// the scalar has no value token.
fn json_gin_value_token<K: AsRef<[u8]>>(
    path: &[K],
    value: BinaryJSONRef<'_>,
) -> Result<Option<u64>, BinaryJSONError> {
    let number = match value.type_code {
        JSON_TYPE_CODE_LITERAL => {
            let tag = match value.value.first() {
                Some(&JSON_LITERAL_NULL) => b'n',
                Some(&JSON_LITERAL_TRUE) => b't',
                Some(&JSON_LITERAL_FALSE) => b'f',
                _ => return Ok(None),
            };
            let mut hasher = JsonGinHasher::new(JSON_GIN_KIND_VALUE, path);
            hasher.write_byte(tag);
            return Ok(Some(hasher.0));
        }
        JSON_TYPE_CODE_STRING => {
            let bytes = value.string_bytes().ok_or(BinaryJSONError::InvalidBinary)?;
            let mut hasher = JsonGinHasher::new(JSON_GIN_KIND_VALUE, path);
            hasher.write_byte(b's');
            hasher.write(bytes);
            return Ok(Some(hasher.0));
        }
        JSON_TYPE_CODE_INT64 => read_u64_le(value.value)? as i64 as f64,
        JSON_TYPE_CODE_UINT64 => read_u64_le(value.value)? as f64,
        JSON_TYPE_CODE_FLOAT64 => f64::from_bits(read_u64_le(value.value)?),
        // DATE, DATETIME, TIMESTAMP, TIME and OPAQUE values are not tokenized.
        _ => return Ok(None),
    };
    // Normalize -0 to +0.
    let number = if number == 0.0 { 0.0 } else { number };
    let mut hasher = JsonGinHasher::new(JSON_GIN_KIND_VALUE, path);
    hasher.write_byte(b'd');
    hasher.write(&number.to_bits().to_be_bytes());
    Ok(Some(hasher.0))
}

/// Go `JSONGinTokens`: the sorted, de-duplicated GIN tokens of a JSON
/// document.
///
/// # Errors
///
/// [`BinaryJSONError::InvalidBinary`] for a malformed binary value.
pub fn json_gin_tokens(value: &BinaryJSON) -> Result<Vec<u64>, BinaryJSONError> {
    let mut tokens = Vec::with_capacity(8);
    let mut path = Vec::with_capacity(4);
    append_json_gin_tokens(&mut tokens, &mut path, value.view())?;
    tokens.sort_unstable();
    tokens.dedup();
    Ok(tokens)
}

/// Go `appendJSONGinTokens`.
fn append_json_gin_tokens<'a>(
    tokens: &mut Vec<u64>,
    path: &mut Vec<&'a [u8]>,
    value: BinaryJSONRef<'a>,
) -> Result<(), BinaryJSONError> {
    match value.type_code {
        JSON_TYPE_CODE_OBJECT => {
            let container = value.container()?;
            for index in 0..container.count {
                path.push(container.key(index)?);
                tokens.push(json_gin_key_token(path));
                let result = append_json_gin_tokens(tokens, path, container.child(index)?);
                path.pop();
                result?;
            }
        }
        JSON_TYPE_CODE_ARRAY => {
            let container = value.container()?;
            for index in 0..container.count {
                append_json_gin_tokens(tokens, path, container.child(index)?)?;
            }
        }
        _ => {
            if let Some(token) = json_gin_value_token(path, value)? {
                tokens.push(token);
            }
        }
    }
    Ok(())
}

/// Go `TIDB_JSON_GIN_TOKENS`' result: the document's tokens as a JSON array
/// of unsigned integers.
///
/// # Errors
///
/// [`BinaryJSONError::InvalidBinary`] for a malformed binary value.
pub fn json_gin_tokens_array(value: &BinaryJSON) -> Result<BinaryJSON, BinaryJSONError> {
    let tokens = json_gin_tokens(value)?;
    BinaryJSON::from_typed_value(&BinaryJSONValue::Array(
        tokens.into_iter().map(BinaryJSONValue::Uint64).collect(),
    ))
}

/// Go `JSONGinRepresentativeToken`: one token that every document
/// containing `value` must have. Value tokens are preferred over key tokens
/// because they are usually more selective. `None` if `value` has no token.
///
/// # Errors
///
/// [`BinaryJSONError::InvalidBinary`] for a malformed binary value.
pub fn json_gin_representative_token(value: &BinaryJSON) -> Result<Option<u64>, BinaryJSONError> {
    json_gin_representative_token_at(&mut Vec::with_capacity(4), value.view())
}

/// Go `jsonGinRepresentativeTokenAt`: like
/// [`json_gin_representative_token`], for `value` located at `path`.
fn json_gin_representative_token_at<'a>(
    path: &mut Vec<&'a [u8]>,
    value: BinaryJSONRef<'a>,
) -> Result<Option<u64>, BinaryJSONError> {
    fn find_value_token<'a>(
        path: &mut Vec<&'a [u8]>,
        value: BinaryJSONRef<'a>,
        key_token: &mut Option<u64>,
    ) -> Result<Option<u64>, BinaryJSONError> {
        match value.type_code {
            JSON_TYPE_CODE_OBJECT => {
                let container = value.container()?;
                for index in 0..container.count {
                    path.push(container.key(index)?);
                    if key_token.is_none() {
                        *key_token = Some(json_gin_key_token(path));
                    }
                    let found = find_value_token(path, container.child(index)?, key_token);
                    path.pop();
                    if let Some(token) = found? {
                        return Ok(Some(token));
                    }
                }
                Ok(None)
            }
            JSON_TYPE_CODE_ARRAY => {
                let container = value.container()?;
                for index in 0..container.count {
                    if let Some(token) = find_value_token(path, container.child(index)?, key_token)?
                    {
                        return Ok(Some(token));
                    }
                }
                Ok(None)
            }
            _ => json_gin_value_token(path, value),
        }
    }
    let mut key_token = None;
    if let Some(token) = find_value_token(path, value, &mut key_token)? {
        return Ok(Some(token));
    }
    Ok(key_token)
}

/// Go `JSONGinPathToken`: the key token that every document must have for
/// the path to exist in it, as used by `JSON_CONTAINS_PATH`. Array
/// selections are dropped because array levels are transparent in GIN
/// paths. `None` if the path contains a wildcard member or `**`, or has no
/// object key (for example `$` or `$[0]`).
pub fn json_gin_path_token(path: &JSONPathExpression) -> Option<u64> {
    let mut keys = Vec::with_capacity(path.legs().len());
    for leg in path.legs() {
        match leg {
            JSONPathLeg::Key(key) => {
                if key == "*" && path.contains_any_asterisk() {
                    // `.*` matches any member; `."*"` is indistinguishable
                    // here, so be conservative.
                    return None;
                }
                keys.push(key.as_bytes());
            }
            // Array levels are transparent.
            JSONPathLeg::Array(_) => {}
            JSONPathLeg::DoubleAsterisk => return None,
        }
    }
    if keys.is_empty() {
        return None;
    }
    Some(json_gin_key_token(&keys))
}

/// Go `JSONGinOverlapTokens`: tokens such that every document `d` with
/// `JSON_OVERLAPS(d, value)` has at least one of them, i.e. the predicate can
/// be served by a union of the token lookups. `None` if no such non-empty
/// set can be built (for example `value` is an empty array, or one of its
/// elements has no token).
///
/// # Errors
///
/// [`BinaryJSONError::InvalidBinary`] for a malformed binary value.
pub fn json_gin_overlap_tokens(value: &BinaryJSON) -> Result<Option<Vec<u64>>, BinaryJSONError> {
    let view = value.view();
    let mut tokens = Vec::new();
    match view.type_code {
        JSON_TYPE_CODE_ARRAY => {
            // d overlaps value iff some element of value equals d or an
            // element of d, which implies d contains it.
            let container = view.container()?;
            for index in 0..container.count {
                let Some(token) =
                    json_gin_representative_token_at(&mut Vec::new(), container.child(index)?)?
                else {
                    return Ok(None);
                };
                tokens.push(token);
            }
        }
        JSON_TYPE_CODE_OBJECT => {
            // d overlaps value iff d is an object sharing a member with
            // value, or an array containing an element equal to value. Both
            // imply d contains {k: v} for some member of value, and
            // tokens({k: v}) ⊆ tokens(value).
            let container = view.container()?;
            for index in 0..container.count {
                let mut path = vec![container.key(index)?];
                let token =
                    match json_gin_representative_token_at(&mut path, container.child(index)?)? {
                        Some(token) => token,
                        None => json_gin_key_token(&path),
                    };
                tokens.push(token);
            }
        }
        _ => {
            let Some(token) = json_gin_representative_token_at(&mut Vec::new(), view)? else {
                return Ok(None);
            };
            tokens.push(token);
        }
    }
    if tokens.is_empty() {
        return Ok(None);
    }
    tokens.sort_unstable();
    tokens.dedup();
    Ok(Some(tokens))
}

#[cfg(test)]
#[path = "json_gin_tests.rs"]
mod tests;
