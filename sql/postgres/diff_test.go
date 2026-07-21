// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package postgres

import (
	"context"
	"testing"

	"ariga.io/atlas/schemahcl"
	"ariga.io/atlas/sql/schema"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestDiff_TableDiff(t *testing.T) {
	type testcase struct {
		name        string
		from, to    *schema.Table
		wantChanges []schema.Change
		wantErr     bool
	}
	tests := []testcase{
		{
			name: "no changes",
			from: &schema.Table{Name: "users", Schema: &schema.Schema{Name: "public"}},
			to:   &schema.Table{Name: "users"},
		},
		{
			name: "change identity attributes",
			from: func() *schema.Table {
				t := &schema.Table{
					Name: "users",
					Columns: []*schema.Column{
						{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "int"}}},
					},
				}
				t.PrimaryKey = &schema.Index{Parts: []*schema.IndexPart{{C: t.Columns[0]}}}
				return t
			}(),
			to: func() *schema.Table {
				t := &schema.Table{
					Name: "users",
					Columns: []*schema.Column{
						{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "int"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024, Increment: 1}}}},
					},
				}
				t.PrimaryKey = &schema.Index{Parts: []*schema.IndexPart{{C: t.Columns[0]}}}
				return t
			}(),
			wantChanges: []schema.Change{
				&schema.ModifyColumn{
					From:   &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "int"}}},
					To:     &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "int"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024, Increment: 1}}}},
					Change: schema.ChangeAttr,
				},
			},
		},
		{
			name: "drop partition key",
			from: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeRange,
					Parts: []*PartitionPart{{C: schema.NewColumn("c")}},
				}),
			to:      schema.NewTable("logs"),
			wantErr: true,
		},
		{
			name: "add partition key",
			from: schema.NewTable("logs"),
			to: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeRange,
					Parts: []*PartitionPart{{C: schema.NewColumn("c")}},
				}),
			wantErr: true,
		},
		{
			name: "change partition key column",
			from: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeRange,
					Parts: []*PartitionPart{{C: schema.NewColumn("c")}},
				}),
			to: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeRange,
					Parts: []*PartitionPart{{C: schema.NewColumn("d")}},
				}),
			wantErr: true,
		},
		{
			name: "change partition key type",
			from: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeRange,
					Parts: []*PartitionPart{{C: schema.NewColumn("c")}},
				}),
			to: schema.NewTable("logs").
				AddAttrs(&Partition{
					T:     PartitionTypeHash,
					Parts: []*PartitionPart{{C: schema.NewColumn("c")}},
				}),
			wantErr: true,
		},
		{
			name: "add check",
			from: &schema.Table{Name: "t1", Schema: &schema.Schema{Name: "public"}},
			to:   &schema.Table{Name: "t1", Attrs: []schema.Attr{&schema.Check{Name: "t1_c1_check", Expr: "(c1 > 1)"}}},
			wantChanges: []schema.Change{
				&schema.AddCheck{
					C: &schema.Check{Name: "t1_c1_check", Expr: "(c1 > 1)"},
				},
			},
		},
		{
			name: "drop check",
			from: &schema.Table{Name: "t1", Attrs: []schema.Attr{&schema.Check{Name: "t1_c1_check", Expr: "(c1 > 1)"}}},
			to:   &schema.Table{Name: "t1"},
			wantChanges: []schema.Change{
				&schema.DropCheck{
					C: &schema.Check{Name: "t1_c1_check", Expr: "(c1 > 1)"},
				},
			},
		},
		{
			name: "add comment",
			from: &schema.Table{Name: "t1", Schema: &schema.Schema{Name: "public"}},
			to:   &schema.Table{Name: "t1", Attrs: []schema.Attr{&schema.Comment{Text: "t1"}}},
			wantChanges: []schema.Change{
				&schema.AddAttr{
					A: &schema.Comment{Text: "t1"},
				},
			},
		},
		{
			name: "drop comment",
			from: &schema.Table{Name: "t1", Schema: &schema.Schema{Name: "public"}, Attrs: []schema.Attr{&schema.Comment{Text: "t1"}}},
			to:   &schema.Table{Name: "t1"},
			wantChanges: []schema.Change{
				&schema.ModifyAttr{
					From: &schema.Comment{Text: "t1"},
					To:   &schema.Comment{Text: ""},
				},
			},
		},
		{
			name: "modify comment",
			from: &schema.Table{Name: "t1", Schema: &schema.Schema{Name: "public"}, Attrs: []schema.Attr{&schema.Comment{Text: "t1"}}},
			to:   &schema.Table{Name: "t1", Attrs: []schema.Attr{&schema.Comment{Text: "t1!"}}},
			wantChanges: []schema.Change{
				&schema.ModifyAttr{
					From: &schema.Comment{Text: "t1"},
					To:   &schema.Comment{Text: "t1!"},
				},
			},
		},
		func() testcase {
			var (
				s    = schema.New("public")
				from = schema.NewTable("t1").
					SetSchema(s).
					AddColumns(
						schema.NewIntColumn("c1", "int").
							SetGeneratedExpr(&schema.GeneratedExpr{Expr: "1", Type: "STORED"}),
					)
				to = schema.NewTable("t1").
					SetSchema(s).
					AddColumns(
						schema.NewIntColumn("c1", "int"),
					)
			)
			return testcase{
				name: "drop generation expression",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyColumn{From: from.Columns[0], To: to.Columns[0], Change: schema.ChangeGenerated},
				},
			}
		}(),
		{
			name: "change generation expression",
			from: schema.NewTable("t1").
				SetSchema(schema.New("public")).
				AddColumns(
					schema.NewIntColumn("c1", "int").
						SetGeneratedExpr(&schema.GeneratedExpr{Expr: "1", Type: "STORED"}),
				),
			to: schema.NewTable("t1").
				SetSchema(schema.New("public")).
				AddColumns(
					schema.NewIntColumn("c1", "int").
						SetGeneratedExpr(&schema.GeneratedExpr{Expr: "2", Type: "STORED"}),
				),
			wantErr: true,
		},
		func() testcase {
			var (
				from = &schema.Table{
					Name: "t1",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "c1", Type: &schema.ColumnType{Raw: "json", Type: &schema.JSONType{T: "json"}}},
						{Name: "c2", Type: &schema.ColumnType{Raw: "int8", Type: &schema.IntegerType{T: "int8"}}},
					},
				}
				to = &schema.Table{
					Name: "t1",
					Columns: []*schema.Column{
						{
							Name:    "c1",
							Type:    &schema.ColumnType{Raw: "json", Type: &schema.JSONType{T: "json"}, Null: true},
							Default: &schema.RawExpr{X: "{}"},
							Attrs:   []schema.Attr{&schema.Comment{Text: "json comment"}},
						},
						{Name: "c3", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
			)
			return testcase{
				name: "columns",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyColumn{
						From:   from.Columns[0],
						To:     to.Columns[0],
						Change: schema.ChangeNull | schema.ChangeComment | schema.ChangeDefault,
					},
					&schema.DropColumn{C: from.Columns[1]},
					&schema.AddColumn{C: to.Columns[1]},
				},
			}
		}(),
		// Modify enum type or values.
		func() testcase {
			var (
				from = schema.NewTable("users").
					SetSchema(schema.New("public")).
					AddColumns(
						schema.NewEnumColumn("enum1", schema.EnumName("enum1"), schema.EnumValues("a")),
						schema.NewEnumColumn("enum3", schema.EnumName("enum3"), schema.EnumValues("a")),
						schema.NewEnumColumn("enum4", schema.EnumName("enum4"), schema.EnumValues("a"), schema.EnumSchema(schema.New("public"))),
					)
				to = schema.NewTable("users").
					SetSchema(schema.New("public")).
					AddColumns(
						// Change type.
						schema.NewEnumColumn("enum1", schema.EnumName("enum2"), schema.EnumValues("a")),
						// No change as schema is optional.
						schema.NewEnumColumn("enum3", schema.EnumName("enum3"), schema.EnumValues("a"), schema.EnumSchema(schema.New("public"))),
						// Enum type was changed (reside in a different schema).
						schema.NewEnumColumn("enum4", schema.EnumName("enum4"), schema.EnumValues("a"), schema.EnumSchema(schema.New("test"))),
					)
			)
			return testcase{
				name: "enums",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyColumn{From: from.Columns[0], To: to.Columns[0], Change: schema.ChangeType},
					&schema.ModifyColumn{From: from.Columns[2], To: to.Columns[2], Change: schema.ChangeType},
				},
			}
		}(),
		// Modify array of type enum.
		func() testcase {
			var (
				from = schema.NewTable("users").
					SetSchema(schema.New("public")).
					AddColumns(
						schema.NewColumn("a1").SetType(&ArrayType{T: "state[]", Type: &schema.EnumType{T: "state", Values: []string{"on", "off"}}}),
						schema.NewColumn("a3").SetType(&ArrayType{T: "state[]", Type: &schema.EnumType{T: "state", Values: []string{"on", "off"}}}),
					)
				to = schema.NewTable("users").
					SetSchema(schema.New("public")).
					AddColumns(
						schema.NewColumn("a1").SetType(&ArrayType{T: "status[]", Type: &schema.EnumType{T: "status", Values: []string{"on", "off"}}}),
						schema.NewColumn("a3").SetType(&ArrayType{T: "state[]", Type: &schema.EnumType{T: "state", Values: []string{"on", "off"}}}),
					)
			)
			return testcase{
				name: "enum arrays",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyColumn{From: from.Columns[0], To: to.Columns[0], Change: schema.ChangeType},
				},
			}
		}(),
		func() testcase {
			var (
				from = &schema.Table{
					Name: "t1",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "c1", Type: &schema.ColumnType{Raw: "json", Type: &schema.JSONType{T: "json"}}, Default: &schema.RawExpr{X: "'{}'"}},
						{Name: "c2", Type: &schema.ColumnType{Raw: "int8", Type: &schema.IntegerType{T: "int8"}}},
						{Name: "c3", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
				to = &schema.Table{
					Name: "t1",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "c1", Type: &schema.ColumnType{Raw: "json", Type: &schema.JSONType{T: "json"}}, Default: &schema.RawExpr{X: "'{}'::json"}},
						{Name: "c2", Type: &schema.ColumnType{Raw: "int8", Type: &schema.IntegerType{T: "int8"}}},
						{Name: "c3", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
			)
			from.Indexes = []*schema.Index{
				{Name: "c1_index", Unique: true, Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[0]}}},
				{Name: "c2_unique", Unique: true, Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}},
				{Name: "c3_predicate", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}},
				{Name: "c4_predicate", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexPredicate{P: "(c4 <> NULL)"}}},
				{Name: "c4_storage_params", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexStorageParams{PagesPerRange: 4}}},
				{Name: "c5_include_no_change", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexInclude{Columns: from.Columns[:1]}}},
				{Name: "c5_include_added", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}},
				{Name: "c5_include_dropped", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexInclude{Columns: from.Columns[:1]}}},
				{Name: "c6_nulls_not_distinct", Unique: true, Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexNullsDistinct{V: true}}},
			}
			to.Indexes = []*schema.Index{
				{Name: "c1_index", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[0]}}},
				{Name: "c3_unique", Unique: true, Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: to.Columns[1]}}},
				{Name: "c3_predicate", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexPredicate{P: "c3 <> NULL"}}},
				{Name: "c4_predicate", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexPredicate{P: "c4 <> NULL"}}},
				{Name: "c4_storage_params", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexStorageParams{PagesPerRange: 2}}},
				{Name: "c5_include_no_change", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexInclude{Columns: from.Columns[:1]}}},
				{Name: "c5_include_added", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexInclude{Columns: from.Columns[:1]}}},
				{Name: "c5_include_dropped", Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}},
				{Name: "c6_nulls_not_distinct", Unique: true, Table: from, Parts: []*schema.IndexPart{{SeqNo: 1, C: from.Columns[1]}}, Attrs: []schema.Attr{&IndexNullsDistinct{V: false}}},
			}
			return testcase{
				name: "indexes",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyIndex{From: from.Indexes[0], To: to.Indexes[0], Change: schema.ChangeUnique},
					&schema.DropIndex{I: from.Indexes[1]},
					&schema.ModifyIndex{From: from.Indexes[2], To: to.Indexes[2], Change: schema.ChangeAttr},
					&schema.ModifyIndex{From: from.Indexes[4], To: to.Indexes[4], Change: schema.ChangeAttr},
					&schema.ModifyIndex{From: from.Indexes[6], To: to.Indexes[6], Change: schema.ChangeAttr},
					&schema.ModifyIndex{From: from.Indexes[7], To: to.Indexes[7], Change: schema.ChangeAttr},
					&schema.ModifyIndex{From: from.Indexes[8], To: to.Indexes[8], Change: schema.ChangeAttr},
					&schema.AddIndex{I: to.Indexes[1]},
				},
			}
		}(),
		func() testcase {
			var (
				from = schema.NewTable("t1").
					SetSchema(schema.New("public")).
					AddColumns(schema.NewIntColumn("c1", "int8"))
				to = schema.NewTable("t1").
					SetSchema(schema.New("public")).
					AddColumns(schema.NewIntColumn("c1", "int8"))
			)
			from.Indexes = []*schema.Index{
				schema.NewIndex("idx1").AddParts(schema.NewColumnPart(from.Columns[0])),
				schema.NewIndex("idx2").AddParts(schema.NewColumnPart(from.Columns[0])),
				schema.NewIndex("idx3").AddParts(schema.NewColumnPart(from.Columns[0])),
				schema.NewIndex("idx4").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_ops"})),
				schema.NewIndex("idx5").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_ops"})),
			}
			to.Indexes = []*schema.Index{
				// A default operator class was added.
				schema.NewIndex("idx1").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_ops"})),
				// Unrecognized operator class with explicit default.
				schema.NewIndex("idx2").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_custom", Default: true})),
				// A default operator class but with custom parameters.
				schema.NewIndex("idx3").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_ops", Params: []struct{ N, V string }{{"signlen", "1"}}})),
				// A default operator class was dropped.
				schema.NewIndex("idx4").AddParts(schema.NewColumnPart(from.Columns[0])),
				// Equal operators.
				schema.NewIndex("idx5").AddParts(schema.NewColumnPart(to.Columns[0]).AddAttrs(&IndexOpClass{Name: "int8_ops"})),
			}
			return testcase{
				name: "operator class",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyIndex{From: from.Indexes[2], To: to.Indexes[2], Change: schema.ChangeParts},
				},
			}
		}(),
		func() testcase {
			from := schema.NewTable("t1").
				SetSchema(schema.New("test")).
				AddColumns(schema.NewStringColumn("id", "varchar"), schema.NewBoolColumn("active", "bool"))
			from.SetPrimaryKey(schema.NewPrimaryKey(from.Columns...))
			to := schema.NewTable("t1").
				SetSchema(schema.New("test")).
				AddColumns(schema.NewStringColumn("id", "varchar"), schema.NewBoolColumn("active", "bool"))
			to.SetPrimaryKey(
				schema.NewPrimaryKey(from.Columns...).
					AddAttrs(&IndexPredicate{P: "active"}),
			)
			return testcase{
				name: "modify primary-key",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyPrimaryKey{
						From:   from.PrimaryKey,
						To:     to.PrimaryKey,
						Change: schema.ChangeAttr,
					},
				},
			}
		}(),
		func() testcase {
			var (
				ref = &schema.Table{
					Name: "t2",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "id", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
						{Name: "ref_id", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
				from = &schema.Table{
					Name: "t1",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "t2_id", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
				to = &schema.Table{
					Name: "t1",
					Schema: &schema.Schema{
						Name: "public",
					},
					Columns: []*schema.Column{
						{Name: "t2_id", Type: &schema.ColumnType{Raw: "int", Type: &schema.IntegerType{T: "int"}}},
					},
				}
			)
			from.ForeignKeys = []*schema.ForeignKey{
				{Table: from, Columns: from.Columns, RefTable: ref, RefColumns: ref.Columns[:1]},
			}
			to.ForeignKeys = []*schema.ForeignKey{
				{Table: to, Columns: to.Columns, RefTable: ref, RefColumns: ref.Columns[1:]},
			}
			return testcase{
				name: "foreign-keys",
				from: from,
				to:   to,
				wantChanges: []schema.Change{
					&schema.ModifyForeignKey{
						From:   from.ForeignKeys[0],
						To:     to.ForeignKeys[0],
						Change: schema.ChangeRefColumn,
					},
				},
			}
		}(),
	}
	for _, tt := range tests {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		mock{m}.version("130000")
		drv, err := Open(db)
		require.NoError(t, err)
		t.Run(tt.name, func(t *testing.T) {
			changes, err := drv.TableDiff(tt.from, tt.to)
			require.Equalf(t, tt.wantErr, err != nil, "got: %v", err)
			require.EqualValues(t, tt.wantChanges, changes)
		})
	}
}

func TestDiff_RealmDiff(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	mock{m}.version("130000")
	drv, err := Open(db)
	to := schema.New("public").
		AddTables(
			schema.NewTable("users").AddColumns(schema.NewIntColumn("t2_id", "int")),
		).
		AddObjects(
			&schema.EnumType{T: "e", Values: []string{"b"}},
		)
	changes, err := drv.RealmDiff(schema.NewRealm(), schema.NewRealm(to))
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.AddSchema{S: to},
		&schema.AddObject{O: to.Objects[0]},
		&schema.AddTable{T: to.Tables[0]},
	}, changes)
}

func TestDiff_SchemaDiff(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	mock{m}.version("130000")
	drv, err := Open(db)
	require.NoError(t, err)
	from := schema.New("public").
		AddTables(schema.NewTable("users"), schema.NewTable("pets")).
		AddObjects(
			&schema.EnumType{T: "dropped"},
			&schema.EnumType{T: "modified", Values: []string{"a"}},
			&schema.EnumType{T: "unchanged"},
			&Function{Name: "dropped_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			&Function{Name: "modified_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			&Function{Name: "unchanged_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			&Function{Name: "modified_func_attrs", Args: "integer", Returns: "SETOF integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
		)
	to := schema.New("public").AddTables(schema.NewTable("users").AddColumns(schema.NewIntColumn("t2_id", "int")), schema.NewTable("groups")).
		AddObjects(
			&schema.EnumType{T: "modified", Values: []string{"b"}},
			&schema.EnumType{T: "unchanged"},
			&schema.EnumType{T: "added"},
			&Function{Name: "modified_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1 + 1", Volatility: "VOLATILE"},
			&Function{Name: "unchanged_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			&Function{Name: "added_func", Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			&Function{Name: "modified_func_attrs", Args: "integer", Returns: "SETOF integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE", Cost: func() *float64 { v := 500.0; return &v }(), Rows: func() *float64 { v := 50.0; return &v }(), Parallel: "SAFE", Set: []FunctionSet{{Name: "search_path", Value: "public"}}},
		)
	changes, err := drv.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.DropObject{O: from.Objects[0]},
		&schema.ModifyObject{From: from.Objects[1], To: to.Objects[0]},
		&schema.DropObject{O: from.Objects[3]},
		&schema.ModifyObject{From: from.Objects[4], To: to.Objects[3]},
		&schema.ModifyObject{From: from.Objects[6], To: to.Objects[6]},
		&schema.AddObject{O: to.Objects[2]},
		&schema.AddObject{O: to.Objects[5]},
		&schema.ModifyTable{T: to.Tables[0], Changes: []schema.Change{&schema.AddColumn{C: to.Tables[0].Columns[0]}}},
		&schema.DropTable{T: from.Tables[1]},
		&schema.AddTable{T: to.Tables[1]},
	}, changes)

	// Add comment.
	from, to = schema.New("public"), schema.New("public").SetComment("comment")
	changes, err = drv.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.ModifySchema{S: to, Changes: schema.Changes{&schema.AddAttr{A: &schema.Comment{Text: "comment"}}}},
	}, changes)
	// Modify comment.
	from.SetComment("boring")
	changes, err = drv.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.ModifySchema{S: to, Changes: schema.Changes{
			&schema.ModifyAttr{
				From: &schema.Comment{Text: "boring"},
				To:   &schema.Comment{Text: "comment"},
			},
		}},
	}, changes)

	t.Run("DefaultComment", func(t *testing.T) {
		from, to := schema.New("public").SetComment("standard public schema"), schema.New("public")
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Empty(t, changes)

		changes, err = drv.SchemaDiff(to, from)
		require.NoError(t, err)
		require.Empty(t, changes)

		from.Name, to.Name = "", ""
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Empty(t, changes)

		from.Name, to.Name = "other", "other"
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Len(t, changes, 1)
		require.EqualValues(t, []schema.Change{
			&schema.ModifySchema{S: to, Changes: schema.Changes{
				&schema.ModifyAttr{
					From: &schema.Comment{Text: "standard public schema"},
					To:   &schema.Comment{Text: ""},
				},
			}},
		}, changes)

		from.Name, to.Name = "public", "public"
		from.SetComment("custom public schema")
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.EqualValues(t, []schema.Change{
			&schema.ModifySchema{S: to, Changes: schema.Changes{
				&schema.ModifyAttr{
					From: &schema.Comment{Text: "custom public schema"},
					To:   &schema.Comment{Text: ""},
				},
			}},
		}, changes)

		// In schema scope, auto created
		// public comment should be ignored.
		drv.(*Driver).schema = "public"
		from.Name, to.Name = "other", "other"
		from.SetComment("standard public schema")
		to.SetComment("standard public schema")
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Empty(t, changes)

		to.SetComment("")
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Empty(t, changes)

		from.Name, to.Name = "public", "public"
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.Empty(t, changes)

		from.SetComment("custom public schema")
		changes, err = drv.SchemaDiff(from, to)
		require.NoError(t, err)
		require.EqualValues(t, []schema.Change{
			&schema.ModifySchema{S: to, Changes: schema.Changes{
				&schema.ModifyAttr{
					From: &schema.Comment{Text: "custom public schema"},
					To:   &schema.Comment{Text: ""},
				},
			}},
		}, changes)
	})
}

func TestDefaultDiff(t *testing.T) {
	changes, err := DefaultDiff.SchemaDiff(
		schema.New("public").
			AddTables(
				schema.NewTable("users").AddColumns(schema.NewIntColumn("id", "int")),
			),
		schema.New("public"),
	)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.IsType(t, &schema.DropTable{}, changes[0])
}

func TestTypeChangedUserDefined(t *testing.T) {
	column := func(typ string) *schema.Column {
		return &schema.Column{Name: "value", Type: &schema.ColumnType{Type: &UserDefinedType{T: typ}}}
	}
	changed, err := typeChanged(column("public.status"), column("public.priority"), "public")
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = typeChanged(column("public.status"), column("status"), "public")
	require.NoError(t, err)
	require.False(t, changed)

	table := schema.NewTable("users").SetSchema(schema.New("public"))
	changed, err = (&diff{conn: &conn{}}).typeChanged(table, column("public.hstore"), column("hstore"))
	require.NoError(t, err)
	require.False(t, changed)
}

func TestGeneratedTypeChange(t *testing.T) {
	column := func(kind string) *schema.Column {
		return schema.NewIntColumn("value", "int").SetGeneratedExpr(&schema.GeneratedExpr{Expr: "source * 2", Type: kind})
	}
	changed, err := (&diff{}).generatedChanged(column("STORED"), column("VIRTUAL"))
	require.False(t, changed)
	require.EqualError(t, err, `changing the generation expression or type for a column "value" is not supported`)
}

func TestDiffNotValidConstraints(t *testing.T) {
	d := &diff{}
	require.True(t, d.ForeignKeyAttrChanged([]schema.Attr{&NotValid{}}, nil))
	require.True(t, d.ForeignKeyAttrChanged(nil, []schema.Attr{&NotValid{}}))
	require.False(t, d.ForeignKeyAttrChanged([]schema.Attr{&NotValid{}}, []schema.Attr{&NotValid{}}))

	from := schema.NewTable("users").AddChecks(&schema.Check{
		Name: "positive_id", Expr: "id > 0", Attrs: []schema.Attr{&NotValid{}},
	})
	to := schema.NewTable("users").AddChecks(&schema.Check{Name: "positive_id", Expr: "id > 0"})
	changes, err := d.TableAttrDiff(from, to, &schema.DiffOptions{})
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{&schema.ModifyCheck{From: from.Attrs[0].(*schema.Check), To: to.Attrs[0].(*schema.Check)}}, changes)
}

func TestDiffUnsupportedSchemaObject(t *testing.T) {
	from := schema.New("public")
	to := schema.New("public").AddObjects(&CompositeType{T: "address"})
	_, err := DefaultDiff.SchemaDiff(from, to)
	require.EqualError(t, err, "diffing schema object of type *postgres.CompositeType is not supported")
}

func TestDiff_Sequences(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	mock{m}.version("130000")
	drv, err := Open(db)
	require.NoError(t, err)
	from := schema.New("public").AddObjects(
		&Sequence{Name: "dropped"},
		&Sequence{Name: "modified", Start: 1, Increment: 1},
		&Sequence{Name: "unchanged", Start: 1, Increment: 1},
	)
	to := schema.New("public").AddObjects(
		&Sequence{Name: "modified", Start: 10, Increment: 5},
		&Sequence{Name: "unchanged"},
		&Sequence{Name: "added"},
	)
	changes, err := drv.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.DropObject{O: from.Objects[0]},
		&schema.ModifyObject{From: from.Objects[1], To: to.Objects[0]},
		&schema.AddObject{O: to.Objects[2]},
	}, changes)
}

func TestDiff_Domains(t *testing.T) {
	from := schema.New("public").AddObjects(
		&DomainType{T: "dropped", Type: &schema.StringType{T: "text"}, Null: true},
		&DomainType{T: "modified", Type: &schema.StringType{T: "text"}, Null: true, Checks: []*schema.Check{{Name: "positive", Expr: "VALUE > 0"}}},
		&DomainType{T: "unchanged", Type: &schema.StringType{T: "text"}, Null: true},
	)
	to := schema.New("public").AddObjects(
		&DomainType{T: "modified", Type: &schema.StringType{T: "text"}, Null: false, Default: &schema.RawExpr{X: "'unknown'"}, Checks: []*schema.Check{{Name: "positive", Expr: "VALUE >= 0"}}},
		&DomainType{T: "unchanged", Type: &schema.StringType{T: "text"}, Null: true},
		&DomainType{T: "added", Type: &schema.StringType{T: "text"}, Null: true},
	)
	changes, err := DefaultDiff.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.DropObject{O: from.Objects[0]},
		&schema.ModifyObject{From: from.Objects[1], To: to.Objects[0]},
		&schema.AddObject{O: to.Objects[2]},
	}, changes)
}

func TestDiff_ViewDiff(t *testing.T) {
	from := schema.New("public").AddViews(
		schema.NewView("active_users", "SELECT id FROM users WHERE active"),
		schema.NewView("secure_users", "SELECT id FROM users").AddAttrs(&ViewOptions{SecurityBarrier: true}),
		schema.NewView("old_users", "SELECT id FROM old_users"),
	)
	to := schema.New("public").AddViews(
		schema.NewView("active_users", "SELECT id FROM users WHERE active = true"),
		schema.NewView("secure_users", "SELECT id FROM users").AddAttrs(&ViewOptions{SecurityInvoker: true}),
		schema.NewView("new_users", "SELECT id FROM new_users"),
	)
	changes, err := DefaultDiff.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.ModifyView{
			From: from.Views[0],
			To:   to.Views[0],
		},
		&schema.ModifyView{
			From: from.Views[1],
			To:   to.Views[1],
		},
		&schema.DropView{V: from.Views[2]},
		&schema.AddView{V: to.Views[2]},
	}, changes)
}

func TestDiff_MaterializedViews(t *testing.T) {
	from := schema.New("public").AddObjects(
		NewMaterializedView("dropped", "SELECT 1"),
		NewMaterializedView("modified", "SELECT 1"),
		NewMaterializedView("unchanged", "SELECT 1"),
	)
	to := schema.New("public").AddObjects(
		NewMaterializedView("modified", "SELECT 2"),
		NewMaterializedView("unchanged", "SELECT 1"),
		NewMaterializedView("added", "SELECT 1"),
	)
	from.Objects[2].(*MaterializedView).AddColumns(&schema.Column{
		Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}, Raw: "integer"},
	})
	to.Objects[1].(*MaterializedView).AddColumns(&schema.Column{
		Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}},
	})
	changes, err := DefaultDiff.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.DropObject{O: from.Objects[0]},
		&schema.ModifyObject{From: from.Objects[1], To: to.Objects[0]},
		&schema.AddObject{O: to.Objects[2]},
	}, changes)
}

func TestDiff_MaterializedViewDefaultAccessMethod(t *testing.T) {
	from := schema.New("public").AddObjects(NewMaterializedView("numbers", "SELECT 1"))
	to := schema.New("public").AddObjects(NewMaterializedView("numbers", "SELECT 1"))
	to.Objects[0].(*MaterializedView).Attrs = append(to.Objects[0].(*MaterializedView).Attrs, &MaterializedViewOptions{AccessMethod: "heap"})
	changes, err := (&diff{conn: &conn{accessMethod: "heap"}}).SchemaObjectDiff(from, to, &schema.DiffOptions{})
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestDiff_TriggerDiff(t *testing.T) {
	fn := &Function{Name: "touch_user", Schema: schema.New("public")}
	fromUsers := schema.NewTable("users").AddTriggers(
		&schema.Trigger{Name: "touch", ActionTime: "BEFORE", Events: []string{"UPDATE"}, ForEach: "ROW", Func: fn},
		&schema.Trigger{Name: "old", ActionTime: "AFTER", Events: []string{"INSERT"}, ForEach: "ROW", Func: fn},
	)
	toUsers := schema.NewTable("users").AddTriggers(
		&schema.Trigger{Name: "touch", ActionTime: "AFTER", Events: []string{"UPDATE"}, ForEach: "ROW", Func: fn},
		&schema.Trigger{Name: "new", ActionTime: "BEFORE", Events: []string{"INSERT"}, ForEach: "ROW", Func: fn},
	)
	from := schema.New("public").AddTables(fromUsers)
	to := schema.New("public").AddTables(toUsers)
	changes, err := DefaultDiff.SchemaDiff(from, to)
	require.NoError(t, err)
	require.EqualValues(t, []schema.Change{
		&schema.ModifyTable{T: toUsers, Changes: []schema.Change{
			&schema.ModifyTrigger{From: fromUsers.Triggers[0], To: toUsers.Triggers[0]},
			&schema.DropTrigger{T: fromUsers.Triggers[1]},
			&schema.AddTrigger{T: toUsers.Triggers[1]},
		}},
	}, changes)
}

func TestDiff_AnnotateChanges(t *testing.T) {
	var cfg struct {
		schemahcl.DefaultExtension
	}
	// language=hcl
	err := schemahcl.New().EvalBytes([]byte(`
concurrent_index {
  add  = true
  drop = true
}
`), &cfg, nil)
	require.NoError(t, err)
	from := schema.New("public").AddTables(schema.NewTable("users").AddIndexes(schema.NewIndex("users_pkey_old").AddColumns(schema.NewIntColumn("id", "int"))))
	to := schema.New("public").AddTables(schema.NewTable("users").AddIndexes(schema.NewIndex("users_pkey_new").AddColumns(schema.NewIntColumn("id", "int"))))
	changes, err := DefaultDiff.SchemaDiff(from, to, func(opts *schema.DiffOptions) { opts.Extra = cfg.DefaultExtension })
	require.NoError(t, err)
	require.Len(t, changes, 1)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "changes", changes)
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `DROP INDEX CONCURRENTLY "public"."users_pkey_old"`, plan.Changes[0].Cmd)
	require.Equal(t, `CREATE INDEX CONCURRENTLY "users_pkey_old" ON "public"."users" ("id")`, plan.Changes[0].Reverse)
	require.Equal(t, `CREATE INDEX CONCURRENTLY "users_pkey_new" ON "public"."users" ("id")`, plan.Changes[1].Cmd)
	require.Equal(t, `DROP INDEX CONCURRENTLY "public"."users_pkey_new"`, plan.Changes[1].Reverse)
}
