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

//! GIN indexes on JSON columns (`docs/design/2026-12-11-gin-index.md`), the
//! port of Go `pkg/planner/core/casetest/indexmerge/gin_index_test.go`:
//! `(doc) USING GIN` is the multi-valued index
//! `((CAST(TIDB_JSON_GIN_TOKENS(doc) AS UNSIGNED ARRAY)))`, and
//! JSON_CONTAINS / JSON_CONTAINS_PATH / MEMBER OF / JSON_OVERLAPS read it
//! through an IndexMerge of token lookups with the predicate re-checked.

use crate::tests_support::row_text;
use crate::Session;

fn error_of(session: &mut Session, sql: &str) -> (u16, String) {
    let error = session
        .run(sql)
        .expect_err("the statement must fail")
        .to_mysql_error();
    (error.code, error.message)
}

/// The `EXPLAIN FORMAT='brief'` rows, one line each.
fn explain_text(session: &mut Session, sql: &str) -> String {
    row_text(session.run(&format!("explain format='brief' {sql}")))
        .into_iter()
        .map(|row| row.join(" "))
        .collect::<Vec<_>>()
        .join("\n")
}

/// The first column of every row, sorted.
fn sorted_ids(session: &mut Session, sql: &str) -> Vec<String> {
    let mut ids: Vec<String> = row_text(session.run(sql))
        .into_iter()
        .map(|mut row| row.swap_remove(0))
        .collect();
    ids.sort_by_key(|id| id.parse::<i64>().unwrap_or(i64::MAX));
    ids
}

/// Go `TestGINIndexDDL`.
#[test]
fn gin_index_ddl() {
    let mut session = Session::new();
    session
        .run("create table t (id int primary key, doc json, s varchar(10))")
        .unwrap();
    session.run("create index g on t (doc) using gin").unwrap();
    session
        .run("alter table t add index g2 (doc) using gin")
        .unwrap();
    session
        .run("create table t2 (id int primary key, doc json, index g (doc) using gin)")
        .unwrap();
    for table in ["t", "t2"] {
        let create = row_text(session.run(&format!("show create table {table}")))[0][1].clone();
        assert!(
            create.contains("KEY `g` ((cast(tidb_json_gin_tokens(`doc`) as unsigned array)))"),
            "{create}"
        );
        // The shown definition can be used to re-create the table.
        session.run(&format!("drop table {table}")).unwrap();
        session.run(&create).unwrap();
    }

    session.run("drop table t").unwrap();
    session
        .run("create table t (id int primary key, doc json, s varchar(10))")
        .unwrap();
    assert_eq!(
        error_of(&mut session, "create index g3 on t (s) using gin"),
        (
            3146,
            "Invalid data type for JSON data in argument 1 to function tidb_json_gin_tokens; \
             a JSON string or JSON type is required."
                .to_owned()
        )
    );
    for sql in [
        "create index g3 on t (doc, s) using gin",
        "create index g3 on t ((doc->'$.a')) using gin",
    ] {
        assert_eq!(
            error_of(&mut session, sql),
            (
                8200,
                "GIN index must specify exactly one JSON column".to_owned()
            ),
            "{sql}"
        );
    }
    for sql in [
        "create unique index g3 on t (doc) using gin",
        "alter table t add unique g3 (doc) using gin",
        "alter table t add primary key g3 (doc) using gin",
        "create table t3 (doc json, unique key g (doc) using gin)",
        "create columnar index g3 on t (doc) using gin",
    ] {
        assert_eq!(
            error_of(&mut session, sql),
            (
                8200,
                "'USING GIN' can be only used for a normal secondary index".to_owned()
            ),
            "{sql}"
        );
    }
    assert_eq!(
        error_of(&mut session, "create index g3 on t (doc(10)) using gin").0,
        8200
    );

    // `gin` is not a reserved word.
    session.run("create table gin (gin int)").unwrap();
    session.run("drop table gin").unwrap();

    // The token function itself.
    let rows = row_text(session.run(
        r#"select tidb_json_gin_tokens(null) is null, tidb_json_gin_tokens(cast('{}' as json)), json_length(tidb_json_gin_tokens(cast('{"a": [1, 1.0, "x"]}' as json)))"#,
    ));
    assert_eq!(rows, vec![vec!["1", "[]", "3"]]);
    assert_eq!(
        error_of(&mut session, r#"select tidb_json_gin_tokens('{"a": 1}')"#).0,
        3146
    );
}

/// Go `TestGINIndexPlan`.
#[test]
fn gin_index_plan() {
    let mut session = Session::new();
    session
        .run("create table t (id int primary key, a int, doc json, index g (doc) using gin)")
        .unwrap();
    session
        .run(
            r#"insert into t values
            (1, 1, '{"a": {"b": 1}, "tags": ["x", "y"]}'),
            (2, 2, '{"a": {"b": 2}}'),
            (3, 3, '[1, 2, "x"]'),
            (4, 4, null),
            (5, 5, '{}'),
            (6, 6, '{"a": [{"b": 1}, {"c": true}]}'),
            (7, 7, '{"a": {"b": 1.0}, "tags": "y"}')"#,
        )
        .unwrap();

    for (cond, merge_type, result) in [
        (
            r#"json_contains(doc, '{"a": {"b": 1}}')"#,
            "intersection",
            &["1", "6", "7"][..],
        ),
        (
            r#"json_contains(doc, '{"tags": ["y"]}')"#,
            "intersection",
            &["1"],
        ),
        (
            r#"json_contains(doc, '{"tags": "y"}')"#,
            "intersection",
            &["1", "7"],
        ),
        (r#"json_contains(doc, '"x"')"#, "union", &["3"]), // a single token
        (r#"json_contains(doc, '[2, 1]')"#, "intersection", &["3"]),
        (
            r#"json_contains_path(doc, 'one', '$.tags', '$.zz')"#,
            "union",
            &["1", "7"],
        ),
        (
            r#"json_contains_path(doc, 'all', '$.a.b', '$.tags')"#,
            "intersection",
            &["1", "7"],
        ),
        (
            r#"json_contains_path(doc, 'one', '$.a[1].c')"#,
            "union",
            &["6"],
        ),
        (r#"'x' member of (doc)"#, "union", &["3"]),
        (r#"2 member of (doc)"#, "union", &["3"]),
        (r#"json_overlaps(doc, '[1, "y"]')"#, "union", &["3"]),
        (
            r#"json_overlaps('{"tags": "y", "q": 1}', doc)"#,
            "union",
            &["7"],
        ),
        (
            r#"json_contains(doc, '{"a": {"b": 1}}') and a > 1"#,
            "intersection",
            &["6", "7"],
        ),
        // Unsupported or unusable predicates.
        (
            r#"json_contains(doc, '{}')"#,
            "",
            &["1", "2", "5", "6", "7"],
        ),
        (r#"json_contains(doc, '[]')"#, "", &["3"]),
        (
            r#"json_contains_path(doc, 'one', '$.*')"#,
            "",
            &["1", "2", "6", "7"],
        ),
        (
            r#"json_contains_path(doc, 'one', '$')"#,
            "",
            &["1", "2", "3", "5", "6", "7"],
        ),
        (
            r#"json_contains(doc, '{"b": 1}', '$.a')"#,
            "",
            &["1", "6", "7"],
        ),
        (
            r#"json_contains(doc, cast(concat('{"a":', a, '}') as json))"#,
            "",
            &[],
        ),
    ] {
        let query = format!("select /*+ use_index_merge(t, g) */ id from t where {cond}");
        let plan = explain_text(&mut session, &query);
        if merge_type.is_empty() {
            assert!(!plan.contains("IndexMerge"), "{cond}\n{plan}");
        } else {
            assert!(plan.contains("IndexMerge"), "{cond}\n{plan}");
            assert!(
                plan.contains(&format!("type: {merge_type}")),
                "{cond}\n{plan}"
            );
            // The original predicate is always re-checked.
            assert!(
                plan.lines().any(|line| line.contains("Selection")
                    && ["json_contains", "json_memberof", "json_overlaps"]
                        .iter()
                        .any(|name| line.contains(name))),
                "{cond}\n{plan}"
            );
        }
        assert_eq!(sorted_ids(&mut session, &query), result, "{cond}");
        assert_eq!(
            sorted_ids(
                &mut session,
                &format!("select /*+ ignore_index(t, g) */ id from t where {cond}")
            ),
            result,
            "{cond}"
        );
    }

    // Prepared statements: plans depending on parameters are not cached,
    // results are always right.
    session
        .run("prepare st from 'select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, ?)'")
        .unwrap();
    for (param, result) in [
        (r#"{"a": {"b": 2}}"#, &["2"][..]),
        (r#"{"tags": "x"}"#, &["1"]),
        ("{}", &["1", "2", "5", "6", "7"]),
    ] {
        session.run(&format!("set @p = '{param}'")).unwrap();
        assert_eq!(
            sorted_ids(&mut session, "execute st using @p"),
            result,
            "{param}"
        );
    }

    // DML keeps the index consistent.
    session
        .run(r#"update t set doc = '{"a": {"b": 3}}' where id = 1"#)
        .unwrap();
    session.run("delete from t where id = 2").unwrap();
    session
        .run(r#"insert into t values (8, 8, '{"a": {"b": 2}}')"#)
        .unwrap();
    assert_eq!(
        sorted_ids(
            &mut session,
            r#"select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, '{"a": {"b": 2}}')"#
        ),
        ["8"]
    );
    assert_eq!(
        sorted_ids(
            &mut session,
            r#"select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, '{"a": {"b": 3}}')"#
        ),
        ["1"]
    );
    session.run("admin check table t").unwrap();
}

/// A deterministic generator (Go `rand.New(rand.NewSource(20261211))`; the
/// sequence differs, the property does not).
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

/// Go `randomGINDoc`, as JSON text.
fn random_gin_doc(rng: &mut Rng, depth: usize) -> String {
    const KEYS: [&str; 4] = ["a", "b", "c", "d"];
    const SCALARS: [&str; 10] = [
        "1", "2", "3", "1.5", r#""x""#, r#""y""#, r#""z""#, "true", "false", "null",
    ];
    let n = rng.intn(10);
    if depth > 0 && n < 4 {
        let mut members = std::collections::BTreeMap::new();
        for _ in 0..rng.intn(4) {
            let key = KEYS[rng.intn(KEYS.len())];
            members.insert(key, random_gin_doc(rng, depth - 1));
        }
        let members: Vec<String> = members
            .into_iter()
            .map(|(key, value)| format!(r#""{key}": {value}"#))
            .collect();
        return format!("{{{}}}", members.join(", "));
    }
    if depth > 0 && n < 6 {
        let len = rng.intn(4);
        let elements: Vec<String> = (0..len).map(|_| random_gin_doc(rng, depth - 1)).collect();
        return format!("[{}]", elements.join(", "));
    }
    SCALARS[rng.intn(SCALARS.len())].to_owned()
}

/// Go `TestGINIndexRandomized`: the index and a full scan agree on random
/// documents and predicates.
#[test]
fn gin_index_randomized() {
    let mut session = Session::new();
    session
        .run("create table t (id int primary key, doc json, index g (doc) using gin) partition by hash(id) partitions 3")
        .unwrap();
    let mut rng = Rng(20_261_211);
    let docs: Vec<String> = (0..300).map(|_| random_gin_doc(&mut rng, 3)).collect();
    let values: Vec<String> = docs
        .iter()
        .enumerate()
        .map(|(i, doc)| format!("({i}, '{doc}')"))
        .collect();
    session
        .run(&format!("insert into t values {}", values.join(",")))
        .unwrap();
    session.run("admin check table t").unwrap();

    let paths = ["$.a", "$.b", "$.a.b", "$.c[0].d", "$[0].a", "$.a.a.a"];
    let mut used_index = 0;
    for i in 0..300 {
        let cond = match i % 4 {
            0 => {
                // Half of the candidates are taken from the data, so that
                // the results are not always empty.
                let candidate = if rng.intn(2) == 0 {
                    docs[rng.intn(docs.len())].clone()
                } else {
                    random_gin_doc(&mut rng, 2)
                };
                format!("json_contains(doc, '{candidate}')")
            }
            1 => format!(
                "json_contains_path(doc, '{}', '{}', '{}')",
                ["one", "all"][rng.intn(2)],
                paths[rng.intn(paths.len())],
                paths[rng.intn(paths.len())]
            ),
            2 => format!("json_overlaps(doc, '{}')", random_gin_doc(&mut rng, 2)),
            _ => format!(
                "cast('{}' as json) member of (doc)",
                random_gin_doc(&mut rng, 1)
            ),
        };
        let query = format!("select /*+ use_index_merge(t, g) */ id from t where {cond}");
        if explain_text(&mut session, &query).contains("IndexMerge") {
            used_index += 1;
        }
        let expected = sorted_ids(
            &mut session,
            &format!("select /*+ ignore_index(t, g) */ id from t where {cond}"),
        );
        assert_eq!(sorted_ids(&mut session, &query), expected, "{cond}");
    }
    assert!(used_index > 150, "{used_index}");
}

/// Go `TestGINIndexBackfill`: ADD INDEX builds the GIN index on existing
/// rows.
#[test]
fn gin_index_backfill() {
    let mut session = Session::new();
    let mut rng = Rng(20_261_211);
    let mut values: Vec<String> = (0..200)
        .map(|i| format!("({i}, '{}')", random_gin_doc(&mut rng, 3)))
        .collect();
    values.extend([
        "(200, null)".to_owned(),
        "(201, '{}')".to_owned(),
        r#"(202, '{"a": {"b": 1}}')"#.to_owned(),
    ]);
    session
        .run("create table t (id int primary key, doc json)")
        .unwrap();
    session
        .run(&format!("insert into t values {}", values.join(",")))
        .unwrap();
    // The index is built on existing rows by the ADD INDEX backfill.
    session
        .run("alter table t add index g (doc) using gin")
        .unwrap();
    session.run("admin check table t").unwrap();
    session.run("admin check index t g").unwrap();
    for cond in [
        r#"json_contains(doc, '{"a": {"b": 1}}')"#,
        r#"json_contains_path(doc, 'one', '$.a.b', '$.c')"#,
        r#"json_overlaps(doc, '["x", 2]')"#,
        "'y' member of (doc)",
    ] {
        let query = format!("select /*+ use_index_merge(t, g) */ id from t where {cond}");
        assert!(
            explain_text(&mut session, &query).contains("IndexMerge"),
            "{cond}"
        );
        let expected = sorted_ids(
            &mut session,
            &format!("select /*+ ignore_index(t, g) */ id from t where {cond}"),
        );
        assert!(!expected.is_empty(), "{cond}");
        assert_eq!(sorted_ids(&mut session, &query), expected, "{cond}");
    }
}
