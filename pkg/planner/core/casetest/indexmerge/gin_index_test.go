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

package indexmerge

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/pingcap/tidb/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func explainText(tk *testkit.TestKit, sql string) string {
	var sb strings.Builder
	for _, row := range tk.MustQuery("explain format='brief' " + sql).Rows() {
		sb.WriteString(fmt.Sprintln(row...))
	}
	return sb.String()
}

func TestGINIndexDDL(t *testing.T) {
	store := testkit.CreateMockStore(t)
	tk := testkit.NewTestKit(t, store)
	tk.MustExec("use test")
	tk.MustExec("create table t (id int primary key, doc json, s varchar(10))")
	tk.MustExec("create index g on t (doc) using gin")
	tk.MustExec("alter table t add index g2 (doc) using gin")
	tk.MustExec("create table t2 (id int primary key, doc json, index g (doc) using gin)")
	for _, tbl := range []string{"t", "t2"} {
		createSQL := tk.MustQuery("show create table " + tbl).Rows()[0][1].(string)
		require.Contains(t, createSQL, "KEY `g` ((cast(tidb_json_gin_tokens(`doc`) as unsigned array)))")
		// The shown definition can be used to re-create the table.
		tk.MustExec("drop table " + tbl)
		tk.MustExec(createSQL)
	}

	tk.MustGetErrMsg("create index g3 on t (s) using gin", "[expression:3146]Invalid data type for JSON data in argument 1 to function tidb_json_gin_tokens; a JSON string or JSON type is required.")
	tk.MustGetErrMsg("create index g3 on t (doc, s) using gin", "[ddl:8200]GIN index must specify exactly one JSON column")
	tk.MustGetErrMsg("create index g3 on t ((doc->'$.a')) using gin", "[ddl:8200]GIN index must specify exactly one JSON column")
	tk.MustGetErrMsg("create unique index g3 on t (doc) using gin", "[ddl:8200]'USING GIN' can be only used for a normal secondary index")
	tk.MustGetErrMsg("alter table t add unique g3 (doc) using gin", "[ddl:8200]'USING GIN' can be only used for a normal secondary index")
	tk.MustGetErrMsg("alter table t add primary key g3 (doc) using gin", "[ddl:8200]'USING GIN' can be only used for a normal secondary index")
	tk.MustGetErrMsg("create columnar index g3 on t (doc) using gin", "[ddl:8200]'USING GIN' can be only used for a normal secondary index")

	// `gin` is not a reserved word.
	tk.MustExec("create table gin (gin int)")
	tk.MustExec("drop table gin")

	// The token function itself.
	tk.MustQuery(`select tidb_json_gin_tokens(null), tidb_json_gin_tokens(cast('{}' as json)), json_length(tidb_json_gin_tokens(cast('{"a": [1, 1.0, "x"]}' as json)))`).
		Check(testkit.Rows("<nil> [] 3"))
	tk.MustGetErrCode(`select tidb_json_gin_tokens('{"a": 1}')`, 3146)
}

func TestGINIndexPlan(t *testing.T) {
	store := testkit.CreateMockStore(t)
	tk := testkit.NewTestKit(t, store)
	tk.MustExec("use test")
	tk.MustExec("create table t (id int primary key, a int, doc json, index g (doc) using gin)")
	tk.MustExec(`insert into t values
		(1, 1, '{"a": {"b": 1}, "tags": ["x", "y"]}'),
		(2, 2, '{"a": {"b": 2}}'),
		(3, 3, '[1, 2, "x"]'),
		(4, 4, null),
		(5, 5, '{}'),
		(6, 6, '{"a": [{"b": 1}, {"c": true}]}'),
		(7, 7, '{"a": {"b": 1.0}, "tags": "y"}')`)

	for _, c := range []struct {
		sql       string
		mergeType string // "" means the GIN index must not be used
		result    []string
	}{
		{`json_contains(doc, '{"a": {"b": 1}}')`, "intersection", []string{"1", "6", "7"}},
		{`json_contains(doc, '{"tags": ["y"]}')`, "intersection", []string{"1"}},
		{`json_contains(doc, '{"tags": "y"}')`, "intersection", []string{"1", "7"}},
		{`json_contains(doc, '"x"')`, "union", []string{"3"}}, // a single token
		{`json_contains(doc, '[2, 1]')`, "intersection", []string{"3"}},
		{`json_contains_path(doc, 'one', '$.tags', '$.zz')`, "union", []string{"1", "7"}},
		{`json_contains_path(doc, 'all', '$.a.b', '$.tags')`, "intersection", []string{"1", "7"}},
		{`json_contains_path(doc, 'one', '$.a[1].c')`, "union", []string{"6"}},
		{`'x' member of (doc)`, "union", []string{"3"}},
		{`2 member of (doc)`, "union", []string{"3"}},
		{`json_overlaps(doc, '[1, "y"]')`, "union", []string{"3"}},
		{`json_overlaps('{"tags": "y", "q": 1}', doc)`, "union", []string{"7"}},
		{`json_contains(doc, '{"a": {"b": 1}}') and a > 1`, "intersection", []string{"6", "7"}},
		// Unsupported or unusable predicates.
		{`json_contains(doc, '{}')`, "", []string{"1", "2", "5", "6", "7"}},
		{`json_contains(doc, '[]')`, "", []string{"3"}},
		{`json_contains_path(doc, 'one', '$.*')`, "", []string{"1", "2", "6", "7"}},
		{`json_contains_path(doc, 'one', '$')`, "", []string{"1", "2", "3", "5", "6", "7"}},
		{`json_contains(doc, '{"b": 1}', '$.a')`, "", []string{"1", "6", "7"}},
		{`json_contains(doc, cast(concat('{"a":', a, '}') as json))`, "", nil},
	} {
		q := "select /*+ use_index_merge(t, g) */ id from t where " + c.sql
		plan := explainText(tk, q)
		if c.mergeType == "" {
			require.NotContains(t, plan, "IndexMerge", c.sql)
		} else {
			require.Contains(t, plan, "IndexMerge", c.sql)
			require.Contains(t, plan, "type: "+c.mergeType, c.sql)
			// The original predicate is always re-checked.
			require.Regexp(t, "Selection.*json_(contains|memberof|overlaps)", plan, c.sql)
		}
		tk.MustQuery(q).Sort().Check(testkit.Rows(c.result...))
		tk.MustQuery("select /*+ ignore_index(t, g) */ id from t where " + c.sql).Sort().Check(testkit.Rows(c.result...))
	}

	// Prepared statements: plans depending on parameters are not cached, results are always right.
	tk.MustExec(`prepare st from 'select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, ?)'`)
	tk.MustExec(`set @p = '{"a": {"b": 2}}'`)
	tk.MustQuery("execute st using @p").Check(testkit.Rows("2"))
	tk.MustExec(`set @p = '{"tags": "x"}'`)
	tk.MustQuery("execute st using @p").Check(testkit.Rows("1"))
	tk.MustExec(`set @p = '{}'`)
	tk.MustQuery("execute st using @p").Sort().Check(testkit.Rows("1", "2", "5", "6", "7"))

	// DML keeps the index consistent.
	tk.MustExec(`update t set doc = '{"a": {"b": 3}}' where id = 1`)
	tk.MustExec(`delete from t where id = 2`)
	tk.MustExec(`insert into t values (8, 8, '{"a": {"b": 2}}')`)
	tk.MustQuery(`select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, '{"a": {"b": 2}}')`).Check(testkit.Rows("8"))
	tk.MustQuery(`select /*+ use_index_merge(t, g) */ id from t where json_contains(doc, '{"a": {"b": 3}}')`).Check(testkit.Rows("1"))
	tk.MustExec("admin check table t")
}

func randomGINDoc(r *rand.Rand, depth int) any {
	keys := []string{"a", "b", "c", "d"}
	switch n := r.Intn(10); {
	case depth > 0 && n < 4:
		m := make(map[string]any)
		for range r.Intn(4) {
			m[keys[r.Intn(len(keys))]] = randomGINDoc(r, depth-1)
		}
		return m
	case depth > 0 && n < 6:
		arr := make([]any, 0, 3)
		for range r.Intn(4) {
			arr = append(arr, randomGINDoc(r, depth-1))
		}
		return arr
	default:
		scalars := []any{1, 2, 3, 1.5, "x", "y", "z", true, false, nil}
		return scalars[r.Intn(len(scalars))]
	}
}

func TestGINIndexRandomized(t *testing.T) {
	store := testkit.CreateMockStore(t)
	tk := testkit.NewTestKit(t, store)
	tk.MustExec("use test")
	tk.MustExec(`create table t (id int primary key, doc json, index g (doc) using gin)
		partition by hash(id) partitions 3`)
	r := rand.New(rand.NewSource(20261211))
	toJSON := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return strings.ReplaceAll(string(b), "'", "''")
	}
	docs := make([]any, 0, 300)
	values := make([]string, 0, 300)
	for i := range 300 {
		doc := randomGINDoc(r, 3)
		docs = append(docs, doc)
		values = append(values, fmt.Sprintf("(%d, '%s')", i, toJSON(doc)))
	}
	tk.MustExec("insert into t values " + strings.Join(values, ","))
	tk.MustExec("admin check table t")

	paths := []string{"$.a", "$.b", "$.a.b", "$.c[0].d", "$[0].a", "$.a.a.a"}
	usedIndex := 0
	for i := range 300 {
		var cond string
		switch i % 4 {
		case 0:
			// half of the candidates are taken from the data, so that the results are not always empty.
			cand := randomGINDoc(r, 2)
			if r.Intn(2) == 0 {
				cand = docs[r.Intn(len(docs))]
			}
			cond = fmt.Sprintf("json_contains(doc, '%s')", toJSON(cand))
		case 1:
			cond = fmt.Sprintf("json_contains_path(doc, '%s', '%s', '%s')",
				[]string{"one", "all"}[r.Intn(2)], paths[r.Intn(len(paths))], paths[r.Intn(len(paths))])
		case 2:
			cond = fmt.Sprintf("json_overlaps(doc, '%s')", toJSON(randomGINDoc(r, 2)))
		case 3:
			cond = fmt.Sprintf("cast('%s' as json) member of (doc)", toJSON(randomGINDoc(r, 1)))
		}
		q := "select /*+ use_index_merge(t, g) */ id from t where " + cond
		if strings.Contains(explainText(tk, q), "IndexMerge") {
			usedIndex++
		}
		expected := tk.MustQuery("select /*+ ignore_index(t, g) */ id from t where " + cond).Sort().Rows()
		tk.MustQuery(q).Sort().Check(expected)
	}
	require.Greater(t, usedIndex, 150)
}

func TestGINIndexBackfill(t *testing.T) {
	store := testkit.CreateMockStore(t)
	tk := testkit.NewTestKit(t, store)
	tk.MustExec("use test")
	r := rand.New(rand.NewSource(20261211))
	values := make([]string, 0, 200)
	for i := range 200 {
		b, err := json.Marshal(randomGINDoc(r, 3))
		require.NoError(t, err)
		values = append(values, fmt.Sprintf("(%d, '%s')", i, strings.ReplaceAll(string(b), "'", "''")))
	}
	values = append(values, "(200, null)", `(201, '{}')`, `(202, '{"a": {"b": 1}}')`)

	origin := tk.MustQuery("select @@global.tidb_enable_dist_task, @@global.tidb_ddl_enable_fast_reorg").Rows()[0]
	defer func() {
		tk.MustExec(fmt.Sprintf("set global tidb_ddl_enable_fast_reorg = %v", origin[1]))
		tk.MustExec(fmt.Sprintf("set global tidb_enable_dist_task = %v", origin[0]))
	}()
	for _, fastReorg := range []string{"OFF", "ON"} {
		// Txn backfill (fast reorg off) and ingest backfill (fast reorg on).
		if fastReorg == "OFF" {
			tk.MustExec("set global tidb_enable_dist_task = OFF")
		}
		tk.MustExec("set global tidb_ddl_enable_fast_reorg = " + fastReorg)
		tk.MustExec("drop table if exists t")
		tk.MustExec("create table t (id int primary key, doc json)")
		tk.MustExec("insert into t values " + strings.Join(values, ","))
		// The index is built on existing rows by the ADD INDEX backfill.
		tk.MustExec("alter table t add index g (doc) using gin")
		tk.MustExec("admin check table t")
		tk.MustExec("admin check index t g")

		for _, cond := range []string{
			`json_contains(doc, '{"a": {"b": 1}}')`,
			`json_contains_path(doc, 'one', '$.a.b', '$.c')`,
			`json_overlaps(doc, '["x", 2]')`,
			`'y' member of (doc)`,
		} {
			q := "select /*+ use_index_merge(t, g) */ id from t where " + cond
			require.Contains(t, explainText(tk, q), "IndexMerge", cond)
			expected := tk.MustQuery("select /*+ ignore_index(t, g) */ id from t where " + cond).Sort().Rows()
			require.NotEmpty(t, expected, cond)
			tk.MustQuery(q).Sort().Check(expected)
		}
	}
}

func TestGINTrigramIndex(t *testing.T) {
	store := testkit.CreateMockStore(t)
	tk := testkit.NewTestKit(t, store)
	tk.MustExec("use test")
	tk.MustExec(`create table t (id int primary key, doc json)`)
	tk.MustExec(`insert into t values
		(1, '{"name": "Alice Smith", "city": "Singapore", "n": 12345}'),
		(2, '{"name": "alice", "tags": ["red", "green"], "addr": {"city": "Seattle"}}'),
		(3, '{"name": "Bob", "addr": {"city": "Singapore"}}'),
		(4, '{"name": ["Alice"]}'),
		(5, '[{"name": "Alice"}]'),
		(6, null),
		(7, '{"name": "50% off_sale"}')`)
	// Built by backfill on existing rows.
	tk.MustExec("create index tg on t (doc) using gin with parser trigram")
	tk.MustExec("create index g on t (doc) using gin")
	createSQL := tk.MustQuery("show create table t").Rows()[0][1].(string)
	require.Contains(t, createSQL, "KEY `tg` ((cast(tidb_json_gin_trgm_tokens(`doc`) as unsigned array)))")
	tk.MustGetErrMsg("create index x on t (doc) using gin with parser ngram", "[ddl:8200]GIN index only supports 'WITH PARSER TRIGRAM'")
	tk.MustGetErrMsg("create index x on t (doc) using gin with parser foo", "[ddl:8200]GIN index only supports 'WITH PARSER TRIGRAM'")

	for _, c := range []struct {
		cond   string
		useTg  bool
		result []string
	}{
		{`doc->>'$.name' like '%lic%'`, true, []string{"1", "2", "4"}}, // row 4: ->> returns '["Alice"]'
		{`doc->>'$.name' like 'Alice%'`, true, []string{"1"}},          // case sensitive; row 4 is '["Alice"]'
		{`doc->>'$.name' like '%ice Sm_th'`, true, []string{"1"}},
		{`json_unquote(json_extract(doc, '$.name')) like '%Smith'`, true, []string{"1"}},
		{`doc->>'$.addr.city' like '%gapor%'`, true, []string{"3"}},
		{`doc->>'$.addr' like '%"city": "Sea%'`, true, []string{"2"}},
		{`doc->>'$.n' like '%234%'`, true, []string{"1"}},
		{`doc->>'$.tags' like '%gree%'`, true, []string{"2"}},
		{`doc->>'$.name' like '%50\% off%'`, true, []string{"7"}},
		{`doc->>'$.name' like '%0|% off|_s%' escape '|'`, true, []string{"7"}},
		// Not usable: too short, not a member path, case insensitive collation, other functions.
		{`doc->>'$.name' like '%li%'`, false, []string{"1", "2", "4"}},
		{`doc->>'$[0].name' like '%lic%'`, false, []string{"1", "2", "4", "5"}}, // $[0] of a non-array is the value itself
		{`doc->>'$.name' like '%LIC%' collate utf8mb4_general_ci`, false, []string{"1", "2", "4"}},
		{`doc->>'$.name' not like '%lic%'`, false, []string{"3", "7"}},
	} {
		q := "select /*+ use_index_merge(t, tg) */ id from t where " + c.cond
		plan := explainText(tk, q)
		if c.useTg {
			require.Contains(t, plan, "index:tg(", c.cond)
			require.Regexp(t, "Selection.*like", plan, c.cond)
		} else {
			require.NotContains(t, plan, "index:tg(", c.cond)
		}
		tk.MustQuery(q).Sort().Check(testkit.Rows(c.result...))
		tk.MustQuery("select /*+ ignore_index(t, tg, g) */ id from t where " + c.cond).Sort().Check(testkit.Rows(c.result...))
	}
	// Each tokenizer only serves its own predicates.
	require.NotContains(t, explainText(tk, `select /*+ use_index_merge(t, g) */ id from t where doc->>'$.name' like '%lic%'`), "IndexMerge")
	require.NotContains(t, explainText(tk, `select /*+ use_index_merge(t, tg) */ id from t where json_contains(doc, '{"name": "Bob"}')`), "index:tg(")

	// Prepared statements with a parameter pattern.
	tk.MustExec(`prepare st from 'select /*+ use_index_merge(t, tg) */ id from t where doc->>''$.name'' like ?'`)
	tk.MustExec(`set @p = '%Smi%'`)
	tk.MustQuery("execute st using @p").Check(testkit.Rows("1"))
	tk.MustExec(`set @p = '%o%'`)
	tk.MustQuery("execute st using @p").Sort().Check(testkit.Rows("3", "7"))

	tk.MustExec(`update t set doc = '{"name": "Carol"}' where id = 1`)
	tk.MustQuery(`select /*+ use_index_merge(t, tg) */ id from t where doc->>'$.name' like '%arol'`).Check(testkit.Rows("1"))
	tk.MustQuery(`select /*+ use_index_merge(t, tg) */ id from t where doc->>'$.name' like '%Smith'`).Check(testkit.Rows())
	tk.MustExec("admin check table t")

	// Randomized: results with the index equal results without it.
	r := rand.New(rand.NewSource(20261211))
	words := []string{"abc", "bcd", "Abc", "xyz", "中文", "a_c", "a%c"}
	randomText := func() string {
		var sb strings.Builder
		for range r.Intn(4) {
			sb.WriteString(words[r.Intn(len(words))])
		}
		return sb.String()
	}
	tk.MustExec("delete from t")
	values := make([]string, 0, 300)
	for i := range 300 {
		doc := map[string]any{"a": randomText(), "b": map[string]any{"c": randomText()}}
		if r.Intn(4) == 0 {
			doc["a"] = []any{randomText(), randomText()}
		}
		b, err := json.Marshal(doc)
		require.NoError(t, err)
		values = append(values, fmt.Sprintf("(%d, '%s')", i, strings.ReplaceAll(strings.ReplaceAll(string(b), `\`, `\\`), "'", "''")))
	}
	tk.MustExec("insert into t values " + strings.Join(values, ","))
	tk.MustExec("admin check table t")
	paths := []string{"$.a", "$.b", "$.b.c"}
	usedIndex := 0
	for range 200 {
		sub := randomText()
		pattern := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(sub, `\`, `\\`), "%", `\%`), "_", `\_`)
		switch r.Intn(3) {
		case 0:
			pattern = "%" + pattern + "%"
		case 1:
			pattern = pattern + "%"
		case 2:
			pattern = "%" + strings.Replace(pattern, "b", "_", 1) + "%"
		}
		cond := fmt.Sprintf("doc->>'%s' like '%s'", paths[r.Intn(len(paths))], strings.ReplaceAll(strings.ReplaceAll(pattern, `\`, `\\`), "'", "''"))
		q := "select /*+ use_index_merge(t, tg) */ id from t where " + cond
		if strings.Contains(explainText(tk, q), "index:tg(") {
			usedIndex++
		}
		expected := tk.MustQuery("select /*+ ignore_index(t, tg, g) */ id from t where " + cond).Sort().Rows()
		tk.MustQuery(q).Sort().Check(expected)
	}
	require.Greater(t, usedIndex, 100)
}
