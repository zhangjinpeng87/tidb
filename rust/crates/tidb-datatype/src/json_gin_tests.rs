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

//! Go `pkg/types/json_gin_test.go`.

use std::collections::BTreeMap;

use super::*;
use crate::{
    contains_binary_json, overlaps_binary_json, parse_json_path_expr, CoreTime, Time, TimeType,
};

fn parse(text: &str) -> BinaryJSON {
    BinaryJSON::parse(text).unwrap()
}

fn tokens(text: &str) -> Vec<u64> {
    json_gin_tokens(&parse(text)).unwrap()
}

fn value_token(path: &[&str], text: &str) -> u64 {
    json_gin_value_token(path, parse(text).view())
        .unwrap()
        .unwrap()
}

#[test]
fn test_json_gin_tokens() {
    // The token encoding is persisted in index data, so it must never
    // change. These are the values the Go implementation produces.
    assert_eq!(tokens(r#"{"a": {}}"#), vec![json_gin_key_token(&["a"])]);
    assert_eq!(value_token(&[], "1"), 0x1363_decf_de3b_89f1);
    assert_eq!(json_gin_key_token(&["a", "b"]), 0x3b19_5a89_2ea9_5920);

    // Structure: key tokens for every member and value tokens for every
    // scalar, arrays are transparent.
    let mut expected = vec![
        json_gin_key_token(&["a"]),
        json_gin_key_token(&["a", "b"]),
        json_gin_key_token(&["tags"]),
        value_token(&["a", "b"], "1"),
        value_token(&["tags"], r#""x""#),
        value_token(&["tags"], r#""y""#),
    ];
    expected.sort_unstable();
    assert_eq!(
        tokens(r#"{"a": {"b": 1}, "tags": ["x", ["y"], "x"]}"#),
        expected
    );

    // Empty documents have no tokens.
    assert!(tokens("{}").is_empty());
    assert!(tokens("[]").is_empty());
    assert!(tokens("[[], {}]").is_empty());

    // Numbers are normalized: 1, 1.0 and -0/0 have the same token.
    assert_eq!(tokens("1"), tokens("1.0"));
    assert_eq!(
        tokens("18446744073709551615"),
        tokens("1.8446744073709552e19")
    );
    assert_eq!(tokens("-0.0"), tokens("0"));
    // Different types and paths have different tokens.
    assert_ne!(tokens("1"), tokens(r#""1""#));
    assert_ne!(tokens("true"), tokens("1"));
    assert_ne!(tokens("null"), tokens("false"));
    assert_ne!(tokens(r#"{"a": 1}"#), tokens(r#"{"b": 1}"#));
    // Key boundaries are encoded: {"ab": {"c": 1}} differs from {"a": {"bc": 1}}.
    assert_ne!(tokens(r#"{"ab": {"c": 1}}"#), tokens(r#"{"a": {"bc": 1}}"#));

    // Scalars of other types only have key tokens.
    let date = Time::new(
        CoreTime::from_date(2020, 1, 1, 0, 0, 0, 0),
        TimeType::Date,
        0,
    )
    .unwrap();
    let doc = BinaryJSON::from_typed_value(&BinaryJSONValue::Object(BTreeMap::from([(
        "d".to_owned(),
        BinaryJSONValue::Time(date),
    )])))
    .unwrap();
    assert_eq!(
        json_gin_tokens(&doc).unwrap(),
        vec![json_gin_key_token(&["d"])]
    );
}

#[test]
fn test_json_gin_tokens_array() {
    let array = json_gin_tokens_array(&parse(r#"{"a": 1}"#)).unwrap();
    let mut expected = vec![json_gin_key_token(&["a"]), value_token(&["a"], "1")];
    expected.sort_unstable();
    let text = format!("[{}, {}]", expected[0], expected[1]);
    assert_eq!(
        crate::compare_binary_json(&array, &parse(&text)),
        std::cmp::Ordering::Equal
    );
    assert_eq!(array.type_code(), JSON_TYPE_CODE_ARRAY);
    assert!(
        json_gin_tokens(&json_gin_tokens_array(&parse("[]")).unwrap())
            .unwrap()
            .is_empty()
    );
}

#[test]
fn test_json_gin_path_token() {
    let path_token = |text: &str| json_gin_path_token(&parse_json_path_expr(text).unwrap());
    let token = path_token("$.a.b").unwrap();
    assert_eq!(token, json_gin_key_token(&["a", "b"]));
    for path in [
        "$.a[0].b",
        "$[*].a.b",
        "$.a[1 to 3].b",
        "$.a[last].b",
        r#"$."a".b"#,
    ] {
        assert_eq!(path_token(path), Some(token), "{path}");
    }
    for path in ["$", "$[0]", "$.*", "$.a.*", "$**.a", "$.a**.b"] {
        assert_eq!(path_token(path), None, "{path}");
    }
}

#[test]
fn test_json_gin_overlap_tokens() {
    let overlap = |text: &str| json_gin_overlap_tokens(&parse(text)).unwrap();
    // One representative token per element, preferring value tokens.
    let mut expected = vec![value_token(&[], "1"), value_token(&["a"], r#""x""#)];
    expected.sort_unstable();
    assert_eq!(overlap(r#"[1, {"a": "x"}]"#), Some(expected));
    // Object members: the value token at the member's path, or its key token.
    let mut expected = vec![value_token(&["a"], "1"), json_gin_key_token(&["b"])];
    expected.sort_unstable();
    assert_eq!(overlap(r#"{"a": 1, "b": {}}"#), Some(expected));
    // No tokens: empty arrays and elements without any token.
    assert_eq!(overlap("[]"), None);
    assert_eq!(overlap("[1, []]"), None);
    assert_eq!(overlap("{}"), None);
}

/// A deterministic generator for the randomized soundness test (Go
/// `rand.New(rand.NewSource(20261211))`; the sequence differs, the property
/// does not).
struct Rng(u64);

impl Rng {
    fn intn(&mut self, n: usize) -> usize {
        // xorshift64*
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        (self.0.wrapping_mul(0x2545_f491_4f6c_dd1d) >> 33) as usize % n
    }
}

fn random_gin_json(rng: &mut Rng, depth: usize) -> BinaryJSONValue {
    const KEYS: [&str; 3] = ["a", "b", "c"];
    let n = rng.intn(10);
    if depth > 0 && n < 3 {
        let mut members = BTreeMap::new();
        for _ in 0..rng.intn(3) {
            members.insert(
                KEYS[rng.intn(KEYS.len())].to_owned(),
                random_gin_json(rng, depth - 1),
            );
        }
        return BinaryJSONValue::Object(members);
    }
    if depth > 0 && n < 5 {
        let len = rng.intn(3);
        return BinaryJSONValue::Array((0..len).map(|_| random_gin_json(rng, depth - 1)).collect());
    }
    match rng.intn(10) {
        0 => BinaryJSONValue::Int64(1),
        1 => BinaryJSONValue::Int64(2),
        2 => BinaryJSONValue::Uint64(2),
        3 => BinaryJSONValue::Float64(1.0),
        4 => BinaryJSONValue::Float64(2.5),
        5 => BinaryJSONValue::String("x".to_owned()),
        6 => BinaryJSONValue::String("y".to_owned()),
        7 => BinaryJSONValue::Bool(true),
        8 => BinaryJSONValue::Bool(false),
        _ => BinaryJSONValue::Null,
    }
}

/// A random document contained in `value`, so that containment tests are
/// not always negative.
fn sub_document(rng: &mut Rng, value: &BinaryJSONValue) -> BinaryJSONValue {
    match value {
        BinaryJSONValue::Object(members) => BinaryJSONValue::Object(
            members
                .iter()
                .filter_map(|(key, value)| {
                    (rng.intn(2) == 0).then(|| (key.clone(), sub_document(rng, value)))
                })
                .collect(),
        ),
        BinaryJSONValue::Array(elements) => {
            if !elements.is_empty() && rng.intn(3) == 0 {
                // A non-array candidate contained in one element.
                let index = rng.intn(elements.len());
                return sub_document(rng, &elements[index]);
            }
            BinaryJSONValue::Array(
                elements
                    .iter()
                    .filter_map(|value| (rng.intn(2) == 0).then(|| sub_document(rng, value)))
                    .collect(),
            )
        }
        other => other.clone(),
    }
}

fn is_subset(sub: &[u64], sup: &[u64]) -> bool {
    sub.iter().all(|token| sup.binary_search(token).is_ok())
}

#[test]
fn test_json_gin_tokens_soundness() {
    let mut rng = Rng(20_261_211);
    let (mut contains_count, mut overlaps_count, mut path_count) = (0, 0, 0);
    let paths: Vec<_> = [
        "$.a", "$.b", "$.a.b", "$.a[0].c", "$[0].b", "$.c.a.b", "$[*].a",
    ]
    .iter()
    .map(|path| (*path, parse_json_path_expr(path).unwrap()))
    .collect();
    for _ in 0..20_000 {
        let doc_value = random_gin_json(&mut rng, 4);
        let doc = BinaryJSON::from_typed_value(&doc_value).unwrap();
        let doc_tokens = json_gin_tokens(&doc).unwrap();
        assert!(doc_tokens.is_sorted());

        let candidate_value = if rng.intn(2) == 0 {
            sub_document(&mut rng, &doc_value)
        } else {
            random_gin_json(&mut rng, 3)
        };
        let candidate = BinaryJSON::from_typed_value(&candidate_value).unwrap();

        // JSON_CONTAINS(doc, candidate) and candidate MEMBER OF (doc) imply
        // tokens(candidate) ⊆ tokens(doc).
        if contains_binary_json(&doc, &candidate).unwrap() {
            contains_count += 1;
            assert!(
                is_subset(&json_gin_tokens(&candidate).unwrap(), &doc_tokens),
                "doc: {doc_value:?}, candidate: {candidate_value:?}"
            );
        }
        // JSON_OVERLAPS(doc, candidate) implies doc has one of the overlap
        // tokens.
        if overlaps_binary_json(&doc, &candidate).unwrap() {
            if let Some(overlap_tokens) = json_gin_overlap_tokens(&candidate).unwrap() {
                overlaps_count += 1;
                assert!(
                    overlap_tokens
                        .iter()
                        .any(|token| doc_tokens.binary_search(token).is_ok()),
                    "doc: {doc_value:?}, candidate: {candidate_value:?}"
                );
            }
        }
        // JSON_CONTAINS_PATH(doc, 'one', path) implies the key token of the
        // path.
        for (text, path) in &paths {
            if doc.extract(std::slice::from_ref(path)).unwrap().is_some() {
                path_count += 1;
                let token = json_gin_path_token(path).unwrap();
                assert!(
                    is_subset(&[token], &doc_tokens),
                    "doc: {doc_value:?}, path: {text}"
                );
            }
        }
    }
    // Make sure the positive cases are well covered.
    assert!(contains_count > 5000, "{contains_count}");
    assert!(overlaps_count > 500, "{overlaps_count}");
    assert!(path_count > 2000, "{path_count}");
}
