// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package postgres

import (
	"context"
	"strconv"
	"testing"

	"ariga.io/atlas/sql/internal/sqltest"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPlanChanges(t *testing.T) {
	tests := []struct {
		changes  []schema.Change
		options  []migrate.PlanOption
		mock     func(mock)
		wantPlan *migrate.Plan
		wantErr  bool
	}{
		{
			changes: []schema.Change{
				&schema.AddSchema{S: schema.New("public").SetComment("public schema")},
				&schema.AddSchema{S: schema.New("test"), Extra: []schema.Clause{&schema.IfNotExists{}}},
				&schema.DropSchema{S: schema.New("test"), Extra: []schema.Clause{&schema.IfExists{}}},
				&schema.DropSchema{S: schema.New("test"), Extra: []schema.Clause{}},
				&schema.ModifySchema{S: schema.New("modify1").SetComment("comment"), Changes: schema.Changes{&schema.AddAttr{A: &schema.Comment{Text: "comment"}}}},
				&schema.ModifySchema{S: schema.New("modify2").SetComment("comment"), Changes: schema.Changes{&schema.ModifyAttr{From: &schema.Comment{Text: "old"}, To: &schema.Comment{Text: "new"}}}},
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE SCHEMA IF NOT EXISTS "public"`,
						Reverse: `DROP SCHEMA "public" CASCADE`,
					},
					{
						Cmd:     `COMMENT ON SCHEMA "public" IS 'public schema'`,
						Reverse: `COMMENT ON SCHEMA "public" IS ''`,
					},
					{
						Cmd:     `CREATE SCHEMA IF NOT EXISTS "test"`,
						Reverse: `DROP SCHEMA "test" CASCADE`,
					},
					{
						Cmd: `DROP SCHEMA IF EXISTS "test" CASCADE`,
					},
					{
						Cmd: `DROP SCHEMA "test" CASCADE`,
					},
					{
						Cmd:     `COMMENT ON SCHEMA "modify1" IS 'comment'`,
						Reverse: `COMMENT ON SCHEMA "modify1" IS ''`,
					},
					{
						Cmd:     `COMMENT ON SCHEMA "modify2" IS 'new'`,
						Reverse: `COMMENT ON SCHEMA "modify2" IS 'old'`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					pets := &schema.Table{
						Name: "pets",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
							{Name: "user_id",
								Type: &schema.ColumnType{
									Type: &schema.IntegerType{T: "bigint"},
								},
							},
						},
					}
					fk := &schema.ForeignKey{
						Symbol:     "pets_user_id_fkey",
						Table:      pets,
						OnUpdate:   schema.NoAction,
						OnDelete:   schema.Cascade,
						RefTable:   users,
						Columns:    []*schema.Column{pets.Columns[1]},
						RefColumns: []*schema.Column{users.Columns[0]},
					}
					fk1 := *fk
					fk1.Symbol += "1"
					pets.ForeignKeys = []*schema.ForeignKey{fk}
					return &schema.ModifyTable{
						T: pets,
						Changes: []schema.Change{
							&schema.DropForeignKey{
								F: fk,
							},
							&schema.DropForeignKey{
								F: &fk1,
								Extra: []schema.Clause{
									&schema.IfExists{},
								},
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "pets" DROP CONSTRAINT "pets_user_id_fkey", DROP CONSTRAINT IF EXISTS "pets_user_id_fkey1"`,
						Reverse: `ALTER TABLE "pets" ADD CONSTRAINT "pets_user_id_fkey1" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, ADD CONSTRAINT "pets_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
							{Name: "name", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar(255)"}}}},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropIndex{
								I: schema.NewIndex("name_index").
									AddParts(schema.NewColumnPart(schema.NewColumn("name"))),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `DROP INDEX "name_index"`,
						Reverse: `CREATE INDEX "name_index" ON "users" ("name")`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
							{Name: "nickname", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar(255)"}}}},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropIndex{
								I: schema.NewUniqueIndex("unique_nickname").
									AddColumns(schema.NewColumn("nickname")).
									AddAttrs(&Constraint{T: "u"}),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" DROP CONSTRAINT "unique_nickname"`,
						Reverse: `ALTER TABLE "users" ADD CONSTRAINT "unique_nickname" UNIQUE ("nickname")`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddSchema{S: &schema.Schema{Name: "test"}},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes:       []*migrate.Change{{Cmd: `CREATE SCHEMA "test"`, Reverse: `DROP SCHEMA "test" CASCADE`}}},
		},
		{
			changes: []schema.Change{
				&schema.DropSchema{S: &schema.Schema{Name: "atlas"}},
			},
			wantPlan: &migrate.Plan{
				Transactional: true,
				Changes:       []*migrate.Change{{Cmd: `DROP SCHEMA "atlas" CASCADE`}},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddObject{
					O: &schema.EnumType{
						T:      "direction",
						Values: []string{"NORTH", "SOUTH"},
						Schema: schema.New("public"),
					},
				},
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}, Attrs: []schema.Attr{&Identity{}, &schema.Comment{}}},
							{Name: "text", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}, Null: true}},
							{Name: "directions", Type: &schema.ColumnType{Type: &ArrayType{T: "direction[]", Type: &schema.EnumType{T: "direction", Values: []string{"NORTH", "SOUTH"}, Schema: schema.New("public")}}}},
							{Name: "states", Type: &schema.ColumnType{Type: &ArrayType{T: "state[]", Type: &schema.EnumType{T: "state", Values: []string{"ON", "OFF"}}}}},
						},
						Attrs: []schema.Attr{
							&schema.Comment{},
							&schema.Check{Name: "id_nonzero", Expr: `("id" > 0)`},
							&schema.Check{Name: "text_len", Expr: `(length("text") > 0)`, Attrs: []schema.Attr{&NoInherit{}}},
							&schema.Check{Name: "a_in_b", Expr: `(a) in (b)`},
							&Partition{T: "HASH", Parts: []*PartitionPart{{C: schema.NewColumn("text")}}},
						},
					},
				},
			},
			mock: func(m mock) {
				m.ExpectQuery(sqltest.Escape("SELECT * FROM pg_type t JOIN pg_namespace n on t.typnamespace = n.oid WHERE t.typname = $1 AND t.typtype = 'e' AND n.nspname = $2")).
					WithArgs("direction", "public").
					WillReturnRows(sqlmock.NewRows([]string{"name"}))
				m.ExpectQuery(sqltest.Escape("SELECT * FROM pg_type t JOIN pg_namespace n on t.typnamespace = n.oid WHERE t.typname = $1 AND t.typtype = 'e'")).
					WithArgs("state").
					WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("state"))
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `CREATE TYPE "public"."direction" AS ENUM ('NORTH', 'SOUTH')`, Reverse: `DROP TYPE "public"."direction"`},
					{Cmd: `CREATE TABLE "posts" ("id" integer NOT NULL GENERATED BY DEFAULT AS IDENTITY, "text" text NULL, "directions" "public"."direction"[] NOT NULL, "states" "state"[] NOT NULL, CONSTRAINT "id_nonzero" CHECK ("id" > 0), CONSTRAINT "text_len" CHECK (length("text") > 0) NO INHERIT, CONSTRAINT "a_in_b" CHECK ((a) in (b))) PARTITION BY HASH ("text")`, Reverse: `DROP TABLE "posts"`},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024}}}},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes:       []*migrate.Change{{Cmd: `CREATE TABLE "posts" ("id" integer NOT NULL GENERATED BY DEFAULT AS IDENTITY (START WITH 1024))`, Reverse: `DROP TABLE "posts"`}},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}},
							{Name: "nid", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}, Attrs: []schema.Attr{&schema.GeneratedExpr{Expr: "id+1"}}},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE TABLE "posts" ("id" integer NOT NULL, "nid" integer NOT NULL GENERATED ALWAYS AS (id+1) STORED)`,
						Reverse: `DROP TABLE "posts"`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						AddColumns(
							schema.NewIntColumn("c1", "int").
								SetGeneratedExpr(&schema.GeneratedExpr{Expr: "id+1"}),
						),
					Changes: []schema.Change{
						&schema.ModifyColumn{
							Change: schema.ChangeGenerated,
							From: schema.NewIntColumn("c1", "int").
								SetGeneratedExpr(&schema.GeneratedExpr{Expr: "id+1"}),
							To: schema.NewIntColumn("c1", "int"),
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd: `ALTER TABLE "posts" ALTER COLUMN "c1" DROP EXPRESSION`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Increment: 2}}}},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes:       []*migrate.Change{{Cmd: `CREATE TABLE "posts" ("id" integer NOT NULL GENERATED BY DEFAULT AS IDENTITY (INCREMENT BY 2))`, Reverse: `DROP TABLE "posts"`}},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "integer"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 100, Increment: 2}}}},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes:       []*migrate.Change{{Cmd: `CREATE TABLE "posts" ("id" integer NOT NULL GENERATED BY DEFAULT AS IDENTITY (START WITH 100 INCREMENT BY 2))`, Reverse: `DROP TABLE "posts"`}},
			},
		},
		{
			changes: []schema.Change{
				&schema.DropTable{T: schema.NewTable("posts").AddColumns(schema.NewIntColumn("id", "int"))},
				&schema.DropTable{T: schema.NewTable("users").AddColumns(schema.NewIntColumn("id", "int")), Extra: []schema.Clause{&Cascade{}}},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `DROP TABLE "posts"`,
						Reverse: `CREATE TABLE "posts" ("id" integer NOT NULL)`,
					},
					{
						Cmd:     `DROP TABLE "users" CASCADE`,
						Reverse: `CREATE TABLE "users" ("id" integer NOT NULL)`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.DropTable{T: schema.NewTable("logs").
					AddColumns(
						schema.NewColumn("status").SetType(&schema.EnumType{T: "status", Values: []string{"on", "off"}, Schema: schema.New("public")}),
					),
				},
				&schema.DropObject{O: &schema.EnumType{T: "status", Values: []string{"on", "off"}, Schema: schema.New("public")}},
				&schema.DropObject{O: &schema.EnumType{T: "state", Values: []string{"on", "off"}, Schema: schema.New("public")}},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `DROP TABLE "logs"`,
						Reverse: `CREATE TABLE "logs" ("status" "public"."status" NOT NULL)`,
					},
					{
						Cmd:     `DROP TYPE "public"."status"`,
						Reverse: `CREATE TYPE "public"."status" AS ENUM ('on', 'off')`,
					},
					{
						Cmd:     `DROP TYPE "public"."state"`,
						Reverse: `CREATE TYPE "public"."state" AS ENUM ('on', 'off')`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.DropTable{
					T: func() *schema.Table {
						id := schema.NewIntColumn("id", "int")
						return schema.NewTable("posts").
							SetComment("a8m's posts").
							AddColumns(id).
							AddIndexes(
								schema.NewIndex("idx").AddColumns(id).SetComment("a8m's index"),
							)
					}(),
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd: `DROP TABLE "posts"`,
						Reverse: []string{
							`CREATE TABLE "posts" ("id" integer NOT NULL)`,
							`CREATE INDEX "idx" ON "posts" ("id")`,
							`COMMENT ON TABLE "posts" IS 'a8m''s posts'`,
							`COMMENT ON INDEX "idx" IS 'a8m''s index'`,
						},
					},
				},
			},
		},
		// Qualified DROP TABLE plan.
		{
			changes: []schema.Change{
				&schema.DropTable{
					T: func() *schema.Table {
						id := schema.NewIntColumn("id", "int")
						return schema.NewTable("posts").
							SetSchema(schema.New("private")).
							SetComment("a8m's posts").
							AddColumns(id).
							AddIndexes(
								schema.NewIndex("idx").AddColumns(id).SetComment("a8m's index"),
							)
					}(),
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd: `DROP TABLE "private"."posts"`,
						Reverse: []string{
							`CREATE TABLE "private"."posts" ("id" integer NOT NULL)`,
							`CREATE INDEX "idx" ON "private"."posts" ("id")`,
							`COMMENT ON TABLE "private"."posts" IS 'a8m''s posts'`,
							`COMMENT ON INDEX "private"."idx" IS 'a8m''s index'`,
						},
					},
				},
			},
		},
		// Drop a primary key.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "int"),
						)
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropPrimaryKey{
								P: schema.NewPrimaryKey(users.Columns...),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" DROP CONSTRAINT "users_pkey"`,
						Reverse: `ALTER TABLE "test"."users" ADD PRIMARY KEY ("id")`,
					},
				},
			},
		},
		// Add a primary key.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "bigint"),
						)
					users.SetPrimaryKey(schema.NewPrimaryKey(users.Columns...))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.AddPrimaryKey{
								P: users.PrimaryKey,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" ADD PRIMARY KEY ("id")`,
						Reverse: `ALTER TABLE "test"."users" DROP CONSTRAINT "users_pkey"`,
					},
				},
			},
		},
		// Add a named unique constraint using index.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "bigint"),
						)
					users.SetPrimaryKey(schema.NewPrimaryKey(users.Columns...))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&AddUniqueConstraint{
								Name:  "users_unique",
								Using: schema.NewUniqueIndex("boring"),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" ADD CONSTRAINT "users_unique" UNIQUE USING INDEX "boring"`,
						Reverse: `ALTER TABLE "test"."users" DROP CONSTRAINT "users_unique"`,
					},
				},
			},
		},
		// Add an unnamed unique constraint using index.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "bigint"),
						)
					users.SetPrimaryKey(schema.NewPrimaryKey(users.Columns...))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&AddUniqueConstraint{
								Using: schema.NewUniqueIndex("boring"),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" ADD UNIQUE USING INDEX "boring"`,
						Reverse: `ALTER TABLE "test"."users" DROP CONSTRAINT "boring"`,
					},
				},
			},
		},
		// Add a named primary key constraint using index.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "bigint"),
						)
					users.SetPrimaryKey(schema.NewPrimaryKey(users.Columns...))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&AddPKConstraint{
								Name:  "users_pkey",
								Using: schema.NewUniqueIndex("users_pkey"),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" ADD CONSTRAINT "users_pkey" PRIMARY KEY USING INDEX "users_pkey"`,
						Reverse: `ALTER TABLE "test"."users" DROP CONSTRAINT "users_pkey"`,
					},
				},
			},
		},
		// Add an unnamed primary key constraint using index.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("test")).
						AddColumns(
							schema.NewIntColumn("id", "bigint"),
						)
					users.SetPrimaryKey(schema.NewPrimaryKey(users.Columns...))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&AddPKConstraint{
								Using: schema.NewUniqueIndex("users_pkey"),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "test"."users" ADD PRIMARY KEY USING INDEX "users_pkey"`,
						Reverse: `ALTER TABLE "test"."users" DROP CONSTRAINT "users_pkey"`,
					},
				},
			},
		},
		// Modify a primary key.
		{
			changes: []schema.Change{
				func() schema.Change {
					dropC, addC := schema.NewStringColumn("email", "text"), schema.NewStringColumn("name", "text")
					users := schema.NewTable("users").
						AddColumns(schema.NewStringColumn("id", "text"), addC, schema.NewStringColumn("last", "text"))
					users.SetPrimaryKey(schema.NewPrimaryKey(addC))
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropColumn{C: dropC},
							&schema.AddColumn{C: addC},
							&schema.ModifyPrimaryKey{
								From: schema.NewPrimaryKey(dropC).
									AddAttrs(&IndexInclude{Columns: users.Columns[2:]}),
								To: users.PrimaryKey,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" DROP CONSTRAINT "users_pkey", DROP COLUMN "email", ADD COLUMN "name" text NOT NULL, ADD PRIMARY KEY ("name")`,
						Reverse: `ALTER TABLE "users" DROP CONSTRAINT "users_pkey", DROP COLUMN "name", ADD COLUMN "email" text NOT NULL, ADD PRIMARY KEY ("email") INCLUDE ("last")`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.AddColumn{
								C: &schema.Column{Name: "name", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar", Size: 255}}, Attrs: []schema.Attr{&schema.Comment{Text: "foo"}}, Default: &schema.Literal{V: "'logged_in'"}},
							},
							&schema.AddColumn{
								C: &schema.Column{Name: "last", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar", Size: 255}}, Attrs: []schema.Attr{&schema.Comment{Text: "bar"}}, Default: &schema.RawExpr{X: "'logged_in'"}},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Name: "id_key",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0], Desc: true},
									},
									Attrs: []schema.Attr{
										&schema.Comment{Text: "comment"},
										&IndexPredicate{P: "success"},
									},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Name: "id_brin",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0], Desc: true},
									},
									Attrs: []schema.Attr{
										&IndexType{T: IndexTypeBRIN},
										&IndexStorageParams{PagesPerRange: 2},
									},
								},
							},
							&schema.AddCheck{
								C: &schema.Check{Name: "name_not_empty", Expr: `("name" <> '')`},
							},
							&schema.AddCheck{
								C:     &schema.Check{Name: "positive_id", Expr: `("id" > 0)`},
								Extra: []schema.Clause{&NotValid{}},
							},
							&schema.DropCheck{
								C: &schema.Check{Name: "id_nonzero", Expr: `("id" <> 0)`},
							},
							&schema.ModifyCheck{
								From: &schema.Check{Name: "id_iseven", Expr: `("id" % 2 = 0)`},
								To:   &schema.Check{Name: "id_iseven", Expr: `(("id") % 2 = 0)`},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Name: "include_key",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
									Attrs: []schema.Attr{
										&IndexInclude{Columns: []*schema.Column{schema.NewColumn("a"), schema.NewColumn("b")}},
									},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Name: "add_con",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
								},
								Extra: []schema.Clause{
									&Concurrently{},
								},
							},
							&schema.DropIndex{
								I: &schema.Index{
									Name: "drop_con",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
								},
								Extra: []schema.Clause{
									&Concurrently{},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Name: "operator_class",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0], Attrs: []schema.Attr{&IndexOpClass{Name: "int8_bloom_ops"}}},
										{C: users.Columns[0], Attrs: []schema.Attr{&IndexOpClass{Name: "int8_minmax_ops"}}},
										{C: users.Columns[0], Attrs: []schema.Attr{&IndexOpClass{Name: "int8_minmax_multi_ops", Params: []struct{ N, V string }{{"values_per_range", "8"}}}}},
									},
									Attrs: []schema.Attr{
										&IndexType{T: IndexTypeBRIN},
									},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Unique: true,
									Name:   "nulls_distinct",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
									Attrs: []schema.Attr{
										&IndexNullsDistinct{V: true},
									},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Unique: true,
									Name:   "nulls_not_distinct",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
									Attrs: []schema.Attr{
										&IndexNullsDistinct{V: false},
									},
								},
							},
							&schema.AddIndex{
								I: &schema.Index{
									Unique: true,
									Name:   "unique_const_nulls_not_distinct",
									Parts: []*schema.IndexPart{
										{C: users.Columns[0]},
									},
									Attrs: []schema.Attr{
										&IndexNullsDistinct{V: false},
										&Constraint{N: "unique_const", T: "u"},
									},
								},
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `DROP INDEX CONCURRENTLY "drop_con"`,
						Reverse: `CREATE INDEX CONCURRENTLY "drop_con" ON "users" ("id")`,
					},
					{
						Cmd:     `ALTER TABLE "users" DROP CONSTRAINT "id_nonzero", ADD COLUMN "name" character varying(255) NOT NULL DEFAULT 'logged_in', ADD COLUMN "last" character varying(255) NOT NULL DEFAULT 'logged_in', ADD CONSTRAINT "name_not_empty" CHECK ("name" <> ''), ADD CONSTRAINT "positive_id" CHECK ("id" > 0) NOT VALID, DROP CONSTRAINT "id_iseven", ADD CONSTRAINT "id_iseven" CHECK (("id") % 2 = 0), ADD CONSTRAINT "unique_const" UNIQUE NULLS NOT DISTINCT ("id")`,
						Reverse: `ALTER TABLE "users" DROP CONSTRAINT "unique_const_nulls_not_distinct", DROP CONSTRAINT "id_iseven", ADD CONSTRAINT "id_iseven" CHECK ("id" % 2 = 0), DROP CONSTRAINT "positive_id", DROP CONSTRAINT "name_not_empty", DROP COLUMN "last", DROP COLUMN "name", ADD CONSTRAINT "id_nonzero" CHECK ("id" <> 0)`,
					},
					{
						Cmd:     `CREATE INDEX "id_key" ON "users" ("id" DESC) WHERE success`,
						Reverse: `DROP INDEX "id_key"`,
					},
					{
						Cmd:     `CREATE INDEX "id_brin" ON "users" USING BRIN ("id" DESC) WITH (pages_per_range = 2)`,
						Reverse: `DROP INDEX "id_brin"`,
					},
					{
						Cmd:     `CREATE INDEX "include_key" ON "users" ("id") INCLUDE ("a", "b")`,
						Reverse: `DROP INDEX "include_key"`,
					},
					{
						Cmd:     `CREATE INDEX CONCURRENTLY "add_con" ON "users" ("id")`,
						Reverse: `DROP INDEX CONCURRENTLY "add_con"`,
					},
					{
						Cmd:     `CREATE INDEX "operator_class" ON "users" USING BRIN ("id" int8_bloom_ops, "id", "id" int8_minmax_multi_ops(values_per_range=8))`,
						Reverse: `DROP INDEX "operator_class"`,
					},
					{
						Cmd:     `CREATE UNIQUE INDEX "nulls_distinct" ON "users" ("id")`,
						Reverse: `DROP INDEX "nulls_distinct"`,
					},
					{
						Cmd:     `CREATE UNIQUE INDEX "nulls_not_distinct" ON "users" ("id") NULLS NOT DISTINCT`,
						Reverse: `DROP INDEX "nulls_not_distinct"`,
					},
					{
						Cmd:     `COMMENT ON COLUMN "users"."name" IS 'foo'`,
						Reverse: `COMMENT ON COLUMN "users"."name" IS ''`,
					},
					{
						Cmd:     `COMMENT ON COLUMN "users"."last" IS 'bar'`,
						Reverse: `COMMENT ON COLUMN "users"."last" IS ''`,
					},
					{
						Cmd:     `COMMENT ON INDEX "id_key" IS 'comment'`,
						Reverse: `COMMENT ON INDEX "id_key" IS ''`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropColumn{
								C: &schema.Column{Name: "name", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar"}}},
							},
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{}, &schema.Comment{Text: "comment"}}},
								To:     &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024}}}},
								Change: schema.ChangeAttr | schema.ChangeComment,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" DROP COLUMN "name", ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1024 SET INCREMENT BY 1 RESTART`,
						Reverse: `ALTER TABLE "users" ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1 SET INCREMENT BY 1 RESTART, ADD COLUMN "name" character varying NOT NULL`,
					},
					{
						Cmd:     `COMMENT ON COLUMN "users"."id" IS ''`,
						Reverse: `COMMENT ON COLUMN "users"."id" IS 'comment'`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.DropColumn{
								C: &schema.Column{Name: "name", Type: &schema.ColumnType{Type: &schema.StringType{T: "varchar"}}},
							},
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 0, Last: 1025}}}},
								To:     &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024}}}},
								Change: schema.ChangeAttr,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" DROP COLUMN "name", ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1024 SET INCREMENT BY 1`,
						Reverse: `ALTER TABLE "users" ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1 SET INCREMENT BY 1, ADD COLUMN "name" character varying NOT NULL`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: &schema.Table{Name: "users", Schema: &schema.Schema{Name: "public"}},
					Changes: []schema.Change{
						&schema.AddAttr{
							A: &schema.Comment{Text: "foo"},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `COMMENT ON TABLE "public"."users" IS 'foo'`, Reverse: `COMMENT ON TABLE "public"."users" IS ''`},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: &schema.Table{Name: "users", Schema: &schema.Schema{Name: "public"}},
					Changes: []schema.Change{
						&schema.ModifyAttr{
							To:   &schema.Comment{Text: "foo"},
							From: &schema.Comment{Text: "bar"},
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `COMMENT ON TABLE "public"."users" IS 'foo'`, Reverse: `COMMENT ON TABLE "public"."users" IS 'bar'`},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.AddObject{
					O: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
				},
				&schema.AddObject{
					O: &schema.EnumType{
						T:      "status",
						Values: []string{"a", "b"},
						Schema: schema.New("test"),
					},
				},
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
							schema.NewEnumColumn("status", schema.EnumName("status"), schema.EnumValues("a", "b"), schema.EnumSchema(schema.New("test"))),
						)
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "state", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}}},
								To:     users.Columns[0],
								Change: schema.ChangeType,
							},
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "status", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}}},
								To:     users.Columns[1],
								Change: schema.ChangeType,
							},
							&schema.DropColumn{
								C: schema.NewEnumColumn("dc1", schema.EnumName("de"), schema.EnumValues("on"), schema.EnumSchema(schema.New("public"))),
							},
							&schema.DropColumn{
								C: schema.NewEnumColumn("dc2", schema.EnumName("de"), schema.EnumValues("on"), schema.EnumSchema(schema.New("public"))),
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `CREATE TYPE "public"."state" AS ENUM ('on', 'off')`, Reverse: `DROP TYPE "public"."state"`},
					{Cmd: `CREATE TYPE "test"."status" AS ENUM ('a', 'b')`, Reverse: `DROP TYPE "test"."status"`},
					{Cmd: `ALTER TABLE "public"."users" ALTER COLUMN "state" TYPE "public"."state", ALTER COLUMN "status" TYPE "test"."status", DROP COLUMN "dc1", DROP COLUMN "dc2"`, Reverse: `ALTER TABLE "public"."users" ADD COLUMN "dc2" "public"."de" NOT NULL, ADD COLUMN "dc1" "public"."de" NOT NULL, ALTER COLUMN "status" TYPE text, ALTER COLUMN "state" TYPE text`},
					{Cmd: `DROP TYPE "public"."de"`, Reverse: `CREATE TYPE "public"."de" AS ENUM ('on')`},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.DropTable{
					T: schema.NewTable("users").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
							schema.NewEnumColumn("status", schema.EnumName("status"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
						),
				},
				&schema.DropObject{
					O: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
				},
				&schema.DropObject{
					O: &schema.EnumType{
						T:      "status",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `DROP TABLE "public"."users"`, Reverse: `CREATE TABLE "public"."users" ("state" "public"."state" NOT NULL, "status" "public"."status" NOT NULL)`},
					{Cmd: `DROP TYPE "public"."state"`, Reverse: `CREATE TYPE "public"."state" AS ENUM ('on', 'off')`},
					{Cmd: `DROP TYPE "public"."status"`, Reverse: `CREATE TYPE "public"."status" AS ENUM ('on', 'off')`},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.DropTable{
					T: schema.NewTable("users").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
							schema.NewEnumColumn("status", schema.EnumName("status"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
						),
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `DROP TABLE "public"."users"`, Reverse: `CREATE TABLE "public"."users" ("state" "public"."state" NOT NULL, "status" "public"."status" NOT NULL)`},
					{Cmd: `DROP TYPE "public"."state"`, Reverse: `CREATE TYPE "public"."state" AS ENUM ('on', 'off')`},
					{Cmd: `DROP TYPE "public"."status"`, Reverse: `CREATE TYPE "public"."status" AS ENUM ('on', 'off')`},
				},
			},
		},
		{
			changes: func() []schema.Change {
				s := schema.New("public").
					AddTables(
						schema.NewTable("t1").
							AddColumns(
								schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
							),
						schema.NewTable("t2").
							AddColumns(
								schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off"), schema.EnumSchema(schema.New("public"))),
							),
					)
				return []schema.Change{
					&schema.DropTable{
						T: s.Tables[0],
					},
					&schema.DropTable{
						T: s.Tables[1],
					},
					&schema.DropObject{
						O: &schema.EnumType{
							T:      "state",
							Values: []string{"on", "off"},
							Schema: schema.New("public"),
						},
					},
				}
			}(),
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `DROP TABLE "public"."t1"`,
						Reverse: `CREATE TABLE "public"."t1" ("state" "public"."state" NOT NULL)`,
					},
					{
						Cmd:     `DROP TABLE "public"."t2"`,
						Reverse: `CREATE TABLE "public"."t2" ("state" "public"."state" NOT NULL)`,
					},
					{
						Cmd:     `DROP TYPE "public"."state"`,
						Reverse: `CREATE TYPE "public"."state" AS ENUM ('on', 'off')`,
					},
				},
			},
		},
		// Append enum value at the end.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off", "unknown"},
						Schema: schema.New("public"),
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'unknown'`},
				},
			},
		},
		// Append enum values at the beginning.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"unknown", "null", "on", "off"},
						Schema: schema.New("public"),
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'unknown' BEFORE 'on'`},
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'null' AFTER 'unknown'`},
				},
			},
		},
		// Append values at beginning, middle and end.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off", "on-off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"start", "on", "null", "off", "unknown", "on-off"},
						Schema: schema.New("public"),
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'start' BEFORE 'on'`},
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'null' AFTER 'on'`},
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'unknown' AFTER 'off'`},
				},
			},
		},
		// Enum reordering.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"off", "on"},
						Schema: schema.New("public"),
					},
				},
			},
			wantErr: true,
		},
		// Enum value dropping.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"off"},
						Schema: schema.New("public"),
					},
				},
			},
			wantErr: true,
		},
		// Modify column type and drop comment.
		{
			changes: []schema.Change{
				&schema.ModifyObject{
					From: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off"},
						Schema: schema.New("public"),
					},
					To: &schema.EnumType{
						T:      "state",
						Values: []string{"on", "off", "unknown"},
						Schema: schema.New("public"),
					},
				},
				func() schema.Change {
					users := schema.NewTable("users").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewEnumColumn("state", schema.EnumName("state"), schema.EnumValues("on", "off")),
						)
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "state", Type: &schema.ColumnType{Type: &schema.EnumType{T: "state", Values: []string{"on", "off"}}}, Attrs: []schema.Attr{&schema.Comment{Text: "foo"}}},
								To:     &schema.Column{Name: "state", Type: &schema.ColumnType{Type: &schema.EnumType{T: "state", Values: []string{"on", "off", "unknown"}}}},
								Change: schema.ChangeComment,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    false,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `ALTER TYPE "public"."state" ADD VALUE 'unknown'`},
					{Cmd: `COMMENT ON COLUMN "public"."users"."state" IS ''`, Reverse: `COMMENT ON COLUMN "public"."users"."state" IS 'foo'`},
				},
			},
		},
		// Modify column comment.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "state", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "state", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}}, Attrs: []schema.Attr{&schema.Comment{Text: "bar"}}},
								To:     &schema.Column{Name: "state", Type: &schema.ColumnType{Type: &schema.StringType{T: "text"}}, Attrs: []schema.Attr{&schema.Comment{Text: "foo"}}},
								Change: schema.ChangeComment,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `COMMENT ON COLUMN "users"."state" IS 'foo'`, Reverse: `COMMENT ON COLUMN "users"."state" IS 'bar'`},
				},
			},
		},
		// Modify index comment.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.ModifyIndex{
								From: schema.NewIndex("id_key").
									AddColumns(users.Columns[0]).
									SetComment("foo"),
								To: schema.NewIndex("id_key").
									AddColumns(users.Columns[0]).
									SetComment("bar"),
								Change: schema.ChangeComment,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{Cmd: `COMMENT ON INDEX "id_key" IS 'bar'`, Reverse: `COMMENT ON INDEX "id_key" IS 'foo'`},
				},
			},
		},
		// Modify default values.
		{
			changes: []schema.Change{
				func() schema.Change {
					users := &schema.Table{
						Name: "users",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
							{Name: "one", Default: &schema.Literal{V: "'one'"}, Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
							{Name: "two", Default: &schema.Literal{V: "'two'"}, Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
						},
					}
					return &schema.ModifyTable{
						T: users,
						Changes: []schema.Change{
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "one", Default: &schema.Literal{V: "'one'"}, Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
								To:     &schema.Column{Name: "one", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
								Change: schema.ChangeDefault,
							},
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "two", Default: &schema.Literal{V: "'two'"}, Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
								To:     &schema.Column{Name: "two", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}},
								Change: schema.ChangeDefault,
							},
							&schema.ModifyColumn{
								From:   &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{}}},
								To:     &schema.Column{Name: "id", Type: &schema.ColumnType{Type: &schema.IntegerType{T: "bigint"}}, Attrs: []schema.Attr{&Identity{Sequence: &Sequence{Start: 1024}}}},
								Change: schema.ChangeAttr,
							},
						},
					}
				}(),
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" ALTER COLUMN "one" DROP DEFAULT, ALTER COLUMN "two" DROP DEFAULT, ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1024 SET INCREMENT BY 1 RESTART`,
						Reverse: `ALTER TABLE "users" ALTER COLUMN "id" SET GENERATED BY DEFAULT SET START WITH 1 SET INCREMENT BY 1 RESTART, ALTER COLUMN "two" SET DEFAULT 'two', ALTER COLUMN "one" SET DEFAULT 'one'`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.RenameTable{
					From: schema.NewTable("t1").SetSchema(schema.New("s1")),
					To:   schema.NewTable("t2").SetSchema(schema.New("s2")),
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "s1"."t1" RENAME TO "s2"."t2"`,
						Reverse: `ALTER TABLE "s2"."t2" RENAME TO "s1"."t1"`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("t1").SetSchema(schema.New("s1")),
					Changes: []schema.Change{
						&schema.RenameColumn{
							From: schema.NewColumn("a"),
							To:   schema.NewColumn("b"),
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "s1"."t1" RENAME COLUMN "a" TO "b"`,
						Reverse: `ALTER TABLE "s1"."t1" RENAME COLUMN "b" TO "a"`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("t1").SetSchema(schema.New("s1")),
					Changes: []schema.Change{
						&schema.RenameColumn{
							From: schema.NewColumn("a"),
							To:   schema.NewColumn("b"),
						},
						&schema.AddColumn{
							C: schema.NewIntColumn("c", "int"),
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "s1"."t1" ADD COLUMN "c" integer NOT NULL`,
						Reverse: `ALTER TABLE "s1"."t1" DROP COLUMN "c"`,
					},
					{
						Cmd:     `ALTER TABLE "s1"."t1" RENAME COLUMN "a" TO "b"`,
						Reverse: `ALTER TABLE "s1"."t1" RENAME COLUMN "b" TO "a"`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("t1").SetSchema(schema.New("s1")),
					Changes: []schema.Change{
						&schema.RenameIndex{
							From: schema.NewIndex("a"),
							To:   schema.NewIndex("b"),
						},
					},
				},
			},
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER INDEX "a" RENAME TO "b"`,
						Reverse: `ALTER INDEX "b" RENAME TO "a"`,
					},
				},
			},
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("t1").SetSchema(schema.New("s1")),
					Changes: []schema.Change{
						&schema.RenameIndex{
							From: schema.NewIndex("a"),
							To:   schema.NewIndex("b"),
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER INDEX "s1"."a" RENAME TO "b"`,
						Reverse: `ALTER INDEX "s1"."b" RENAME TO "a"`,
					},
				},
			},
		},
		// Invalid serial type.
		{
			changes: []schema.Change{
				&schema.AddTable{
					T: &schema.Table{
						Name: "posts",
						Columns: []*schema.Column{
							{Name: "id", Type: &schema.ColumnType{Type: &SerialType{T: "serial"}, Null: true}},
						},
					},
				},
			},
			wantErr: true,
		},
		// Drop serial sequence.
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewIntColumn("c1", "integer"),
							schema.NewIntColumn("c2", "integer"),
						),
					Changes: schema.Changes{
						&schema.ModifyColumn{
							From:   schema.NewColumn("c1").SetType(&SerialType{T: "smallserial"}),
							To:     schema.NewIntColumn("c1", "integer"),
							Change: schema.ChangeType,
							Extra: []schema.Clause{
								&ConvertUsing{X: "c1::int"},
							},
						},
						&schema.ModifyColumn{
							From:   schema.NewColumn("c2").SetType(&SerialType{T: "serial", SequenceName: "previous_name"}),
							To:     schema.NewIntColumn("c2", "integer"),
							Change: schema.ChangeType,
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "public"."posts" ALTER COLUMN "c1" DROP DEFAULT, ALTER COLUMN "c1" TYPE integer USING c1::int, ALTER COLUMN "c2" DROP DEFAULT`,
						Reverse: `ALTER TABLE "public"."posts" ALTER COLUMN "c2" SET DEFAULT nextval('"public"."previous_name"'), ALTER COLUMN "c1" SET DEFAULT nextval('"public"."posts_c1_seq"'), ALTER COLUMN "c1" TYPE smallint`,
					},
					{
						Cmd:     `DROP SEQUENCE IF EXISTS "public"."posts_c1_seq"`,
						Reverse: `CREATE SEQUENCE IF NOT EXISTS "public"."posts_c1_seq" OWNED BY "public"."posts"."c1"`,
					},
					{
						Cmd:     `DROP SEQUENCE IF EXISTS "public"."previous_name"`,
						Reverse: `CREATE SEQUENCE IF NOT EXISTS "public"."previous_name" OWNED BY "public"."posts"."c2"`,
					},
				},
			},
		},
		// Add serial sequence.
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
							schema.NewColumn("c2").SetType(&SerialType{T: "bigserial"}),
						),
					Changes: schema.Changes{
						&schema.ModifyColumn{
							From:   schema.NewIntColumn("c1", "integer"),
							To:     schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
							Change: schema.ChangeType,
						},
						&schema.ModifyColumn{
							From:   schema.NewIntColumn("c2", "integer"),
							To:     schema.NewColumn("c2").SetType(&SerialType{T: "bigserial"}),
							Change: schema.ChangeType,
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE SEQUENCE IF NOT EXISTS "public"."posts_c1_seq" OWNED BY "public"."posts"."c1"`,
						Reverse: `DROP SEQUENCE IF EXISTS "public"."posts_c1_seq"`,
					},
					{
						Cmd:     `CREATE SEQUENCE IF NOT EXISTS "public"."posts_c2_seq" OWNED BY "public"."posts"."c2"`,
						Reverse: `DROP SEQUENCE IF EXISTS "public"."posts_c2_seq"`,
					},
					{
						Cmd:     `ALTER TABLE "public"."posts" ALTER COLUMN "c1" SET DEFAULT nextval('"public"."posts_c1_seq"'), ALTER COLUMN "c2" SET DEFAULT nextval('"public"."posts_c2_seq"'), ALTER COLUMN "c2" TYPE bigint`,
						Reverse: `ALTER TABLE "public"."posts" ALTER COLUMN "c2" DROP DEFAULT, ALTER COLUMN "c2" TYPE integer, ALTER COLUMN "c1" DROP DEFAULT`,
					},
				},
			},
		},
		// Change underlying sequence type.
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
							schema.NewColumn("c2").SetType(&SerialType{T: "bigserial"}),
						),
					Changes: schema.Changes{
						&schema.ModifyColumn{
							From:   schema.NewColumn("c1").SetType(&SerialType{T: "smallserial"}),
							To:     schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
							Change: schema.ChangeType,
						},
						&schema.ModifyColumn{
							From:   schema.NewColumn("c2").SetType(&SerialType{T: "serial"}),
							To:     schema.NewColumn("c2").SetType(&SerialType{T: "bigserial"}),
							Change: schema.ChangeType,
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "public"."posts" ALTER COLUMN "c1" TYPE integer, ALTER COLUMN "c2" TYPE bigint`,
						Reverse: `ALTER TABLE "public"."posts" ALTER COLUMN "c2" TYPE integer, ALTER COLUMN "c1" TYPE smallint`,
					},
				},
			},
		},
		// Empty qualifier.
		{
			changes: []schema.Change{
				&schema.AddObject{
					O: &schema.EnumType{
						T:      "enum",
						Values: []string{"a"},
						Schema: schema.New("ignored"),
					},
				},
				&schema.AddTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("test1")).
						AddColumns(
							schema.NewEnumColumn("c1", schema.EnumName("enum"), schema.EnumValues("a"), schema.EnumSchema(schema.New("test2"))),
						),
				},
			},
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE TYPE "enum" AS ENUM ('a')`,
						Reverse: `DROP TYPE "enum"`,
					},
					{
						Cmd:     `CREATE TABLE "posts" ("c1" "enum" NOT NULL)`,
						Reverse: `DROP TABLE "posts"`,
					},
				},
			},
		},
		// Empty sequence qualifier.
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
						),
					Changes: schema.Changes{
						&schema.ModifyColumn{
							From:   schema.NewIntColumn("c1", "integer"),
							To:     schema.NewColumn("c1").SetType(&SerialType{T: "serial"}),
							Change: schema.ChangeType,
						},
					},
				},
			},
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE SEQUENCE IF NOT EXISTS "posts_c1_seq" OWNED BY "posts"."c1"`,
						Reverse: `DROP SEQUENCE IF EXISTS "posts_c1_seq"`,
					},
					{
						Cmd:     `ALTER TABLE "posts" ALTER COLUMN "c1" SET DEFAULT nextval('"posts_c1_seq"')`,
						Reverse: `ALTER TABLE "posts" ALTER COLUMN "c1" DROP DEFAULT`,
					},
				},
			},
		},
		// Empty index qualifier.
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("posts").
						SetSchema(schema.New("public")).
						AddColumns(
							schema.NewIntColumn("c", "int"),
						),
					Changes: schema.Changes{
						&schema.AddIndex{
							I: schema.NewIndex("i").AddColumns(schema.NewIntColumn("c", "int")),
						},
					},
				},
			},
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `CREATE INDEX "i" ON "posts" ("c")`,
						Reverse: `DROP INDEX "i"`,
					},
				},
			},
		},
		// Foreign keys should be dropped before the tables they reference.
		{
			changes: func() []schema.Change {
				usersT := schema.NewTable("users").SetSchema(schema.New("public")).AddColumns(schema.NewIntColumn("id", "int"))
				postsT := schema.NewTable("posts").SetSchema(schema.New("public")).
					AddColumns(schema.NewIntColumn("id", "int"), schema.NewIntColumn("author_id", "int"))
				postsT.AddForeignKeys(schema.NewForeignKey("author").AddColumns(postsT.Columns[1]).SetRefTable(usersT).AddRefColumns(usersT.Columns...))
				return []schema.Change{
					&schema.DropTable{T: usersT},
					&schema.ModifyTable{T: postsT, Changes: []schema.Change{&schema.DropForeignKey{F: postsT.ForeignKeys[0]}}},
				}
			}(),
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "posts" DROP CONSTRAINT "author"`,
						Reverse: `ALTER TABLE "posts" ADD CONSTRAINT "author" FOREIGN KEY ("author_id") REFERENCES "users" ("id")`,
					},
					{
						Cmd:     `DROP TABLE "users"`,
						Reverse: `CREATE TABLE "users" ("id" integer NOT NULL)`,
					},
				},
			},
		},
		// Empty qualifier in multi-schema mode should fail.
		{
			changes: []schema.Change{
				&schema.AddTable{T: schema.NewTable("t1").SetSchema(schema.New("s1")).AddColumns(schema.NewIntColumn("a", "int"))},
				&schema.AddTable{T: schema.NewTable("t2").SetSchema(schema.New("s2")).AddColumns(schema.NewIntColumn("a", "int"))},
			},
			options: []migrate.PlanOption{
				func(o *migrate.PlanOptions) { o.SchemaQualifier = new(string) },
			},
			wantErr: true,
		},
		{
			changes: []schema.Change{
				&schema.ModifyTable{
					T: schema.NewTable("users").
						AddColumns(schema.NewColumn("name").SetType(&schema.StringType{T: "text"}).AddAttrs(&schema.Collation{V: "ja-x-icu"})),
					Changes: []schema.Change{
						&schema.ModifyColumn{
							From:   schema.NewColumn("name").SetType(&schema.StringType{T: "text"}),
							To:     schema.NewColumn("name").SetType(&schema.StringType{T: "text"}).AddAttrs(&schema.Collation{V: "ja-x-icu"}),
							Change: schema.ChangeType,
						},
					},
				},
			},
			wantPlan: &migrate.Plan{
				Reversible:    true,
				Transactional: true,
				Changes: []*migrate.Change{
					{
						Cmd:     `ALTER TABLE "users" ALTER COLUMN "name" TYPE text COLLATE "ja-x-icu"`,
						Reverse: `ALTER TABLE "users" ALTER COLUMN "name" TYPE text`,
					},
				},
			},
		},
	}
	for i, tt := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			db, mk, err := sqlmock.New()
			require.NoError(t, err)
			m := mock{mk}
			m.version("150000")
			if tt.mock != nil {
				tt.mock(m)
			}
			drv, err := Open(db)
			require.NoError(t, err)
			plan, err := drv.PlanChanges(context.Background(), "wantPlan", tt.changes, tt.options...)
			if tt.wantErr {
				require.Error(t, err, "expect plan to fail")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantPlan.Reversible, plan.Reversible)
			require.Equal(t, tt.wantPlan.Transactional, plan.Transactional)
			for i, c := range plan.Changes {
				require.Equal(t, tt.wantPlan.Changes[i].Cmd, c.Cmd)
				require.Equal(t, tt.wantPlan.Changes[i].Reverse, c.Reverse)
			}
		})
	}
}

func TestDefaultPlan(t *testing.T) {
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTable{T: schema.NewTable("t1").SetSchema(schema.New("s1")).AddColumns(schema.NewIntColumn("a", "int"))},
	})
	require.NoError(t, err)
	require.Equal(t, 1, len(changes.Changes))
	require.Equal(t, `CREATE TABLE "s1"."t1" ("a" integer NOT NULL)`, changes.Changes[0].Cmd)

	err = DefaultPlan.ApplyChanges(context.Background(), []schema.Change{
		&schema.AddTable{T: schema.NewTable("t1").AddColumns(schema.NewIntColumn("a", "int"))},
	})
	require.EqualError(t, err, `create "t1" table: cannot execute statements without a database connection. use Open to create a new Driver`)
}

func TestPlanViews(t *testing.T) {
	s := schema.New("public")
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddView{V: schema.NewView("v1", "SELECT 1").SetSchema(s).AddAttrs(&ViewOptions{SecurityBarrier: true})},
		&schema.ModifyView{
			From: schema.NewView("v2", "SELECT 1").SetSchema(s),
			To:   schema.NewView("v2", "SELECT 2").SetSchema(s).AddAttrs(&ViewOptions{SecurityInvoker: true, CheckOption: "local"}),
		},
		&schema.DropView{V: schema.NewView("v3", "SELECT 3").SetSchema(s).AddAttrs(&ViewOptions{CheckOption: "cascaded"})},
	})
	require.NoError(t, err)
	require.Len(t, changes.Changes, 3)
	require.Equal(t, `CREATE VIEW "public"."v1" WITH (security_barrier = true) AS SELECT 1`, changes.Changes[0].Cmd)
	require.Equal(t, `DROP VIEW "public"."v1"`, changes.Changes[0].Reverse)
	require.Equal(t, `CREATE OR REPLACE VIEW "public"."v2" WITH (security_invoker = true, check_option = local) AS SELECT 2`, changes.Changes[1].Cmd)
	require.Equal(t, `CREATE OR REPLACE VIEW "public"."v2" AS SELECT 1`, changes.Changes[1].Reverse)
	require.Equal(t, `DROP VIEW "public"."v3"`, changes.Changes[2].Cmd)
	require.Equal(t, `CREATE VIEW "public"."v3" WITH (check_option = cascaded) AS SELECT 3`, changes.Changes[2].Reverse)
}

func TestPlanMaterializedViews(t *testing.T) {
	s := schema.New("public")
	id := schema.NewIntColumn("id", "int")
	add := NewMaterializedView("active_mv", "SELECT id FROM users WHERE active").
		SetSchema(s).
		SetComment("active snapshot").
		AddColumns(id).
		AddIndexes(&schema.Index{Name: "active_mv_id_idx", Parts: []*schema.IndexPart{{C: id}}})
	add.Attrs = append(add.Attrs, &MaterializedViewOptions{
		Unpopulated: true, AccessMethod: "heap", Tablespace: "fastspace", StorageParams: []string{"fillfactor=80"},
	})
	from := NewMaterializedView("search_mv", "SELECT id FROM users").SetSchema(s).AddColumns(schema.NewIntColumn("id", "int"))
	toID := schema.NewIntColumn("id", "int")
	to := NewMaterializedView("search_mv", "SELECT id FROM users").
		SetSchema(s).
		AddColumns(toID).
		AddIndexes(&schema.Index{Name: "search_mv_id_idx", Parts: []*schema.IndexPart{{C: toID}}})
	dropID := schema.NewIntColumn("id", "int")
	drop := NewMaterializedView("old_mv", "SELECT id FROM old_users").
		SetSchema(s).
		AddColumns(dropID).
		AddIndexes(&schema.Index{Name: "old_mv_id_idx", Parts: []*schema.IndexPart{{C: dropID}}})
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: add},
		&schema.ModifyObject{From: from, To: to},
		&schema.DropObject{O: drop},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 5)
	require.Equal(t, `CREATE MATERIALIZED VIEW "public"."active_mv" USING "heap" WITH (fillfactor=80) TABLESPACE "fastspace" AS SELECT id FROM users WHERE active WITH NO DATA`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP MATERIALIZED VIEW "public"."active_mv"`, plan.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON MATERIALIZED VIEW "public"."active_mv" IS 'active snapshot'`, plan.Changes[1].Cmd)
	require.Equal(t, `CREATE INDEX "active_mv_id_idx" ON "public"."active_mv" ("id")`, plan.Changes[2].Cmd)
	require.Equal(t, `CREATE INDEX "search_mv_id_idx" ON "public"."search_mv" ("id")`, plan.Changes[3].Cmd)
	require.Equal(t, `DROP MATERIALIZED VIEW "public"."old_mv"`, plan.Changes[4].Cmd)
	require.Equal(t, []string{
		`CREATE MATERIALIZED VIEW "public"."old_mv" AS SELECT id FROM old_users`,
		`CREATE INDEX "old_mv_id_idx" ON "public"."old_mv" ("id")`,
	}, plan.Changes[4].Reverse)
}

func TestPlanMaterializedViewDependencies(t *testing.T) {
	s := schema.New("public")
	users := schema.NewTable("users").SetSchema(s).AddColumns(schema.NewIntColumn("id", "int"))
	base := NewMaterializedView("base_mv", "SELECT id FROM users").SetSchema(s).AddDeps(users)
	child := NewMaterializedView("child_mv", "SELECT id FROM base_mv").SetSchema(s).AddDeps(base)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: child},
		&schema.AddObject{O: base},
		&schema.AddTable{T: users},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 3)
	require.Equal(t, `CREATE TABLE "public"."users" ("id" integer NOT NULL)`, plan.Changes[0].Cmd)
	require.Equal(t, `CREATE MATERIALIZED VIEW "public"."base_mv" AS SELECT id FROM users`, plan.Changes[1].Cmd)
	require.Equal(t, `CREATE MATERIALIZED VIEW "public"."child_mv" AS SELECT id FROM base_mv`, plan.Changes[2].Cmd)
}

func TestPlanMaterializedViewOptionsChange(t *testing.T) {
	s := schema.New("public")
	from := NewMaterializedView("events", "SELECT id FROM events").SetSchema(s)
	to := NewMaterializedView("events", "SELECT id FROM events").SetSchema(s)
	to.Attrs = append(to.Attrs, &MaterializedViewOptions{Unpopulated: true, Tablespace: "archive"})
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.ModifyObject{From: from, To: to},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `DROP MATERIALIZED VIEW "public"."events"`, plan.Changes[0].Cmd)
	require.Equal(t, `CREATE MATERIALIZED VIEW "public"."events" TABLESPACE "archive" AS SELECT id FROM events WITH NO DATA`, plan.Changes[1].Cmd)
}

func TestPlanFunctions(t *testing.T) {
	s := schema.New("public")
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: &Function{
			Name:       "add_one",
			Schema:     s,
			Args:       "n integer",
			Returns:    "SETOF integer",
			Lang:       "sql",
			Body:       "SELECT n + 1",
			Volatility: "IMMUTABLE",
			Strict:     true,
			Cost:       func() *float64 { v := 500.0; return &v }(),
			Rows:       func() *float64 { v := 50.0; return &v }(),
			Parallel:   "SAFE",
			Set:        []FunctionSet{{Name: "search_path", Value: "public"}},
			Attrs:      []schema.Attr{&schema.Comment{Text: "adds one"}},
		}},
		&schema.ModifyObject{
			From: &Function{Name: "f", Schema: s, Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"},
			To:   &Function{Name: "f", Schema: s, Args: "integer", Returns: "integer", Lang: "sql", Body: "SELECT $1 + 1", Volatility: "STABLE", SecurityDefiner: true},
		},
		&schema.DropObject{O: &Function{Name: "old", Schema: s, Args: "text", Returns: "text", Lang: "sql", Body: "SELECT $1", Volatility: "VOLATILE"}},
	})
	require.NoError(t, err)
	require.Len(t, changes.Changes, 4)
	require.Equal(t, `CREATE FUNCTION "public"."add_one" (n integer) RETURNS SETOF integer LANGUAGE "sql" IMMUTABLE STRICT PARALLEL SAFE COST 500 ROWS 50 SET search_path = 'public' AS 'SELECT n + 1'`, changes.Changes[0].Cmd)
	require.Equal(t, `DROP FUNCTION "public"."add_one" (n integer)`, changes.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON FUNCTION "public"."add_one" (n integer) IS 'adds one'`, changes.Changes[1].Cmd)
	require.Equal(t, `CREATE OR REPLACE FUNCTION "public"."f" (integer) RETURNS integer LANGUAGE "sql" STABLE SECURITY DEFINER AS 'SELECT $1 + 1'`, changes.Changes[2].Cmd)
	require.Equal(t, `CREATE OR REPLACE FUNCTION "public"."f" (integer) RETURNS integer LANGUAGE "sql" VOLATILE AS 'SELECT $1'`, changes.Changes[2].Reverse)
	require.Equal(t, `DROP FUNCTION "public"."old" (text)`, changes.Changes[3].Cmd)
	require.Equal(t, `CREATE FUNCTION "public"."old" (text) RETURNS text LANGUAGE "sql" VOLATILE AS 'SELECT $1'`, changes.Changes[3].Reverse)
}

func TestPlanFunctionReturnTypeChange(t *testing.T) {
	s := schema.New("public")
	from := &Function{Name: "answer", Schema: s, Returns: "integer", Lang: "sql", Body: "SELECT 42", Volatility: "VOLATILE"}
	to := &Function{Name: "answer", Schema: s, Returns: "bigint", Lang: "sql", Body: "SELECT 42", Volatility: "VOLATILE"}
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.ModifyObject{From: from, To: to},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `DROP FUNCTION "public"."answer" ()`, plan.Changes[0].Cmd)
	require.Equal(t, `CREATE FUNCTION "public"."answer" () RETURNS bigint LANGUAGE "sql" VOLATILE AS 'SELECT 42'`, plan.Changes[1].Cmd)
}

func TestPlanFunctionReplacementDependencies(t *testing.T) {
	s := schema.New("public")
	fromF := &Function{Name: "answer", Schema: s, Returns: "integer", Lang: "sql", Body: "SELECT 42", Volatility: "VOLATILE"}
	toF := &Function{Name: "answer", Schema: s, Returns: "bigint", Lang: "sql", Body: "SELECT 42", Volatility: "VOLATILE"}
	fromV := schema.NewView("answers", "SELECT answer()").SetSchema(s).
		AddColumns(schema.NewIntColumn("answer", "integer")).AddDeps(fromF)
	toV := schema.NewView("answers", "SELECT answer()").SetSchema(s).
		AddColumns(schema.NewIntColumn("answer", "bigint")).AddDeps(toF)
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.ModifyObject{From: fromF, To: toF},
		&schema.ModifyView{From: fromV, To: toV},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 4)
	require.Equal(t, `DROP VIEW "public"."answers"`, plan.Changes[0].Cmd)
	require.Equal(t, `DROP FUNCTION "public"."answer" ()`, plan.Changes[1].Cmd)
	require.Equal(t, `CREATE FUNCTION "public"."answer" () RETURNS bigint LANGUAGE "sql" VOLATILE AS 'SELECT 42'`, plan.Changes[2].Cmd)
	require.Equal(t, `CREATE VIEW "public"."answers" AS SELECT answer()`, plan.Changes[3].Cmd)
}

func TestPlanIncompatibleViewChange(t *testing.T) {
	s := schema.New("public")
	from := schema.NewView("users_v", "SELECT id FROM users").SetSchema(s).
		AddColumns(schema.NewIntColumn("id", "int"))
	to := schema.NewView("users_v", "SELECT name FROM users").SetSchema(s).
		AddColumns(schema.NewStringColumn("name", "text"))
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.ModifyView{From: from, To: to},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `DROP VIEW "public"."users_v"`, plan.Changes[0].Cmd)
	require.Equal(t, `CREATE VIEW "public"."users_v" AS SELECT name FROM users`, plan.Changes[1].Cmd)
}

func TestPlanTriggerEnabled(t *testing.T) {
	s := schema.New("public")
	tbl := schema.NewTable("users").SetSchema(s)
	fn := &Function{Name: "audit", Schema: s}
	trigger := func(mode string) *schema.Trigger {
		tr := &schema.Trigger{Name: "audit", Table: tbl, ActionTime: "AFTER", Events: []string{"INSERT"}, ForEach: "ROW", Func: fn}
		if mode != "O" {
			tr.Attrs = append(tr.Attrs, &TriggerEnabled{V: mode})
		}
		return tr
	}
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTrigger{T: trigger("D")},
		&schema.ModifyTrigger{From: trigger("O"), To: trigger("R")},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 3)
	require.Equal(t, `CREATE TRIGGER "audit" AFTER INSERT ON "public"."users" FOR EACH ROW EXECUTE FUNCTION "public"."audit" ()`, plan.Changes[0].Cmd)
	require.Equal(t, `ALTER TABLE "public"."users" DISABLE TRIGGER "audit"`, plan.Changes[1].Cmd)
	require.Equal(t, `ALTER TABLE "public"."users" ENABLE REPLICA TRIGGER "audit"`, plan.Changes[2].Cmd)
	require.Equal(t, `ALTER TABLE "public"."users" ENABLE TRIGGER "audit"`, plan.Changes[2].Reverse)
}

func TestPlanTriggerPostgres10(t *testing.T) {
	s := schema.New("public")
	tbl := schema.NewTable("users").SetSchema(s)
	tr := &schema.Trigger{
		Name: "audit", Table: tbl, ActionTime: "AFTER", Events: []string{"INSERT"}, ForEach: "ROW",
		Func: &Function{Name: "audit", Schema: s},
	}
	plan, err := (&planApply{conn: &conn{version: 10_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddTrigger{T: tr}})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `CREATE TRIGGER "audit" AFTER INSERT ON "public"."users" FOR EACH ROW EXECUTE PROCEDURE "public"."audit" ()`, plan.Changes[0].Cmd)
}

func TestPlanVirtualGeneratedColumn(t *testing.T) {
	table := schema.NewTable("metrics").AddColumns(
		schema.NewIntColumn("source", "int"),
		schema.NewIntColumn("computed", "int").SetGeneratedExpr(&schema.GeneratedExpr{Expr: "source * 2", Type: "VIRTUAL"}),
	)
	plan, err := (&planApply{conn: &conn{version: 18_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddTable{T: table}})
	require.NoError(t, err)
	require.Equal(t, `CREATE TABLE "metrics" ("source" integer NOT NULL, "computed" integer NOT NULL GENERATED ALWAYS AS (source * 2) VIRTUAL)`, plan.Changes[0].Cmd)

	_, err = (&planApply{conn: &conn{version: 17_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddTable{T: table}})
	require.ErrorContains(t, err, `virtual generated column "computed" requires PostgreSQL 18 or later`)
}

func TestPlanVersionedIndexFeatures(t *testing.T) {
	table := schema.NewTable("users")
	id := schema.NewIntColumn("id", "int")
	extra := schema.NewIntColumn("extra", "int")
	table.AddColumns(id, extra)

	include := schema.NewIndex("include_idx").AddColumns(id).AddAttrs(&IndexInclude{Columns: []*schema.Column{extra}})
	table.AddIndexes(include)
	_, err := (&planApply{conn: &conn{version: 10_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTable{T: table},
	})
	require.ErrorContains(t, err, `index "include_idx" uses INCLUDE, which requires PostgreSQL 11 or later`)

	nulls := schema.NewUniqueIndex("nulls_idx").AddColumns(id).AddAttrs(&IndexNullsDistinct{V: false})
	table.Indexes = []*schema.Index{nulls}
	nulls.Table = table
	_, err = (&planApply{conn: &conn{version: 14_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTable{T: table},
	})
	require.ErrorContains(t, err, `index "nulls_idx" uses NULLS NOT DISTINCT, which requires PostgreSQL 15 or later`)
}

func TestPlanVersionedViewFeatures(t *testing.T) {
	s := schema.New("public")
	v := schema.NewView("secure_users", "SELECT 1").SetSchema(s).AddAttrs(&ViewOptions{SecurityInvoker: true})
	_, err := (&planApply{conn: &conn{version: 14_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddView{V: v}})
	require.EqualError(t, err, `view "secure_users" uses security_invoker, which requires PostgreSQL 15 or later`)

	m := NewMaterializedView("events", "SELECT 1").SetSchema(s)
	m.Attrs = append(m.Attrs, &MaterializedViewOptions{AccessMethod: "heap"})
	_, err = (&planApply{conn: &conn{version: 11_00_00}}).PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddObject{O: m}})
	require.EqualError(t, err, `materialized view "events" uses an access method, which requires PostgreSQL 12 or later`)
}

func TestPlanNotValidConstraints(t *testing.T) {
	s := schema.New("public")
	parentID := schema.NewIntColumn("id", "int")
	parent := schema.NewTable("parents").SetSchema(s).AddColumns(parentID)
	childID := schema.NewIntColumn("parent_id", "int")
	child := schema.NewTable("children").SetSchema(s).AddColumns(childID)
	child.AddForeignKeys(&schema.ForeignKey{
		Symbol: "children_parent_fk", Table: child, Columns: []*schema.Column{childID},
		RefTable: parent, RefColumns: []*schema.Column{parentID}, Attrs: []schema.Attr{&NotValid{}},
	})
	child.AddChecks(&schema.Check{Name: "positive_parent", Expr: "parent_id > 0", Attrs: []schema.Attr{&NotValid{}}})
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{&schema.AddTable{T: child}})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 2)
	require.Equal(t, `CREATE TABLE "public"."children" ("parent_id" integer NOT NULL)`, plan.Changes[0].Cmd)
	require.Equal(t, `ALTER TABLE "public"."children" ADD CONSTRAINT "children_parent_fk" FOREIGN KEY ("parent_id") REFERENCES "public"."parents" ("id") NOT VALID, ADD CONSTRAINT "positive_parent" CHECK (parent_id > 0) NOT VALID`, plan.Changes[1].Cmd)
}

func TestPlanValidateConstraints(t *testing.T) {
	s := schema.New("public")
	parentID := schema.NewIntColumn("id", "int")
	parent := schema.NewTable("parents").SetSchema(s).AddColumns(parentID)
	childID := schema.NewIntColumn("parent_id", "int")
	child := schema.NewTable("children").SetSchema(s).AddColumns(childID)
	fromFK := &schema.ForeignKey{
		Symbol: "children_parent_fk", Table: child, Columns: []*schema.Column{childID},
		RefTable: parent, RefColumns: []*schema.Column{parentID}, Attrs: []schema.Attr{&NotValid{}},
	}
	toFK := &schema.ForeignKey{
		Symbol: "children_parent_fk", Table: child, Columns: []*schema.Column{childID},
		RefTable: parent, RefColumns: []*schema.Column{parentID},
	}
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.ModifyTable{T: child, Changes: []schema.Change{
			&schema.ModifyForeignKey{
				From:   fromFK,
				To:     toFK,
				Change: schema.ChangeAttr,
			},
			&schema.ModifyCheck{
				From: &schema.Check{Name: "positive_parent", Expr: "parent_id > 0", Attrs: []schema.Attr{&NotValid{}}},
				To:   &schema.Check{Name: "positive_parent", Expr: "parent_id > 0"},
			},
		}},
	})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `ALTER TABLE "public"."children" VALIDATE CONSTRAINT "children_parent_fk", VALIDATE CONSTRAINT "positive_parent"`, plan.Changes[0].Cmd)
	require.Empty(t, plan.Changes[0].Reverse)
}

func TestPlanUnsupportedSchemaObject(t *testing.T) {
	s := schema.New("public")
	_, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: &CompositeType{T: "address", Schema: s}},
	})
	require.EqualError(t, err, "adding schema object of type *postgres.CompositeType is not supported")
}

func TestPlanEnumComment(t *testing.T) {
	s := schema.New("public")
	from := &schema.EnumType{T: "status", Schema: s, Values: []string{"open"}, Attrs: []schema.Attr{&schema.Comment{Text: "old"}}}
	to := &schema.EnumType{T: "status", Schema: s, Values: []string{"open"}, Attrs: []schema.Attr{&schema.Comment{Text: "new"}}}
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{&schema.ModifyObject{From: from, To: to}})
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	require.Equal(t, `COMMENT ON TYPE "public"."status" IS 'new'`, plan.Changes[0].Cmd)
	require.Equal(t, `COMMENT ON TYPE "public"."status" IS 'old'`, plan.Changes[0].Reverse)

	plan, err = DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{&schema.DropObject{O: to}})
	require.NoError(t, err)
	require.Equal(t, []string{`CREATE TYPE "public"."status" AS ENUM ('open')`, `COMMENT ON TYPE "public"."status" IS 'new'`}, plan.Changes[0].Reverse)
}

func TestPlanSequences(t *testing.T) {
	s := schema.New("public")
	min, max := int64(2), int64(100)
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: &Sequence{
			Name:      "order_seq",
			Schema:    s,
			Type:      &schema.IntegerType{T: "integer"},
			Start:     10,
			Increment: 5,
			Min:       &min,
			Max:       &max,
			Cache:     3,
			Cycle:     true,
			Attrs:     []schema.Attr{&schema.Comment{Text: "order numbers"}},
		}},
		&schema.ModifyObject{
			From: &Sequence{Name: "plain_seq", Schema: s},
			To:   &Sequence{Name: "plain_seq", Schema: s, Start: 20, Increment: 2},
		},
		&schema.DropObject{O: &Sequence{Name: "old_seq", Schema: s}},
	})
	require.NoError(t, err)
	require.Len(t, changes.Changes, 4)
	require.Equal(t, `CREATE SEQUENCE "public"."order_seq" AS integer START WITH 10 INCREMENT BY 5 MINVALUE 2 MAXVALUE 100 CACHE 3 CYCLE`, changes.Changes[0].Cmd)
	require.Equal(t, `DROP SEQUENCE "public"."order_seq"`, changes.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON SEQUENCE "public"."order_seq" IS 'order numbers'`, changes.Changes[1].Cmd)
	require.Equal(t, `ALTER SEQUENCE "public"."plain_seq" START WITH 20 INCREMENT BY 2`, changes.Changes[2].Cmd)
	require.Equal(t, `ALTER SEQUENCE "public"."plain_seq" START WITH 1 INCREMENT BY 1`, changes.Changes[2].Reverse)
	require.Equal(t, `DROP SEQUENCE "public"."old_seq"`, changes.Changes[3].Cmd)
	require.Equal(t, `CREATE SEQUENCE "public"."old_seq"`, changes.Changes[3].Reverse)
}

func TestPlanDomains(t *testing.T) {
	s := schema.New("public")
	add := &DomainType{
		T:       "email",
		Schema:  s,
		Type:    &schema.StringType{T: "text"},
		Null:    false,
		Default: &schema.RawExpr{X: "'unknown'"},
		Checks:  []*schema.Check{{Name: "email_check", Expr: "VALUE LIKE '%@%'"}},
		Attrs:   []schema.Attr{&schema.Comment{Text: "email domain"}, &schema.Collation{V: "custom_ci"}},
	}
	from := &DomainType{
		T:      "positive",
		Schema: s,
		Type:   &schema.IntegerType{T: "integer"},
		Null:   true,
		Checks: []*schema.Check{{Name: "positive_check", Expr: "VALUE > 0"}},
	}
	to := &DomainType{
		T:       "positive",
		Schema:  s,
		Type:    &schema.IntegerType{T: "integer"},
		Null:    false,
		Default: &schema.RawExpr{X: "1"},
		Checks:  []*schema.Check{{Name: "positive_check", Expr: "VALUE >= 0"}, {Name: "small_check", Expr: "VALUE < 100"}},
		Attrs:   []schema.Attr{&schema.Comment{Text: "positive ints"}},
	}
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddObject{O: add},
		&schema.ModifyObject{From: from, To: to},
		&schema.DropObject{O: &DomainType{T: "old_domain", Schema: s, Type: &schema.StringType{T: "text"}, Null: true}},
	})
	require.NoError(t, err)
	require.Len(t, changes.Changes, 9)
	require.Equal(t, `CREATE DOMAIN "public"."email" AS text COLLATE "custom_ci" DEFAULT 'unknown' NOT NULL CONSTRAINT "email_check" CHECK (VALUE LIKE '%@%')`, changes.Changes[0].Cmd)
	require.Equal(t, `DROP DOMAIN "public"."email"`, changes.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON DOMAIN "public"."email" IS 'email domain'`, changes.Changes[1].Cmd)
	require.Equal(t, `ALTER DOMAIN "public"."positive" SET DEFAULT 1`, changes.Changes[2].Cmd)
	require.Equal(t, `ALTER DOMAIN "public"."positive" DROP DEFAULT`, changes.Changes[2].Reverse)
	require.Equal(t, `ALTER DOMAIN "public"."positive" SET NOT NULL`, changes.Changes[3].Cmd)
	require.Equal(t, `ALTER DOMAIN "public"."positive" DROP NOT NULL`, changes.Changes[3].Reverse)
	require.Equal(t, `ALTER DOMAIN "public"."positive" DROP CONSTRAINT "positive_check"`, changes.Changes[4].Cmd)
	require.Equal(t, `ALTER DOMAIN "public"."positive" ADD CONSTRAINT "positive_check" CHECK (VALUE > 0)`, changes.Changes[4].Reverse)
	require.Equal(t, `ALTER DOMAIN "public"."positive" ADD CONSTRAINT "positive_check" CHECK (VALUE >= 0)`, changes.Changes[5].Cmd)
	require.Equal(t, `ALTER DOMAIN "public"."positive" DROP CONSTRAINT "positive_check"`, changes.Changes[5].Reverse)
	require.Equal(t, `ALTER DOMAIN "public"."positive" ADD CONSTRAINT "small_check" CHECK (VALUE < 100)`, changes.Changes[6].Cmd)
	require.Equal(t, `COMMENT ON DOMAIN "public"."positive" IS 'positive ints'`, changes.Changes[7].Cmd)
	require.Equal(t, `DROP DOMAIN "public"."old_domain"`, changes.Changes[8].Cmd)
	require.Equal(t, `CREATE DOMAIN "public"."old_domain" AS text`, changes.Changes[8].Reverse)
}

func TestPlanDomainDependencies(t *testing.T) {
	s := schema.New("public")
	d := &DomainType{T: "email", Schema: s, Type: &schema.StringType{T: "text"}, Null: true}
	tbl := schema.NewTable("users").SetSchema(s).AddColumns(&schema.Column{
		Name: "email",
		Type: &schema.ColumnType{Type: d, Null: true},
	})
	fn := &Function{
		Name:       "normalize_email",
		Schema:     s,
		Args:       "email",
		Returns:    "email",
		Lang:       "sql",
		Body:       "SELECT $1",
		Volatility: "IMMUTABLE",
		Deps:       []schema.Object{d},
	}
	plan, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTable{T: tbl},
		&schema.AddObject{O: fn},
		&schema.AddObject{O: d},
	})
	require.NoError(t, err)
	domain, table, function := -1, -1, -1
	for i, c := range plan.Changes {
		switch c.Cmd {
		case `CREATE DOMAIN "public"."email" AS text`:
			domain = i
		case `CREATE TABLE "public"."users" ("email" "public"."email" NULL)`:
			table = i
		case `CREATE FUNCTION "public"."normalize_email" (email) RETURNS email LANGUAGE "sql" IMMUTABLE AS 'SELECT $1'`:
			function = i
		}
	}
	require.NotEqual(t, -1, domain)
	require.NotEqual(t, -1, table)
	require.NotEqual(t, -1, function)
	require.Less(t, domain, table)
	require.Less(t, domain, function)
}

func TestPlanTriggers(t *testing.T) {
	s := schema.New("public")
	users := schema.NewTable("users").SetSchema(s)
	fn := &Function{Name: "touch_user", Schema: s}
	add := &schema.Trigger{
		Name:       "touch",
		Table:      users,
		ActionTime: "BEFORE",
		Events:     []string{"UPDATE"},
		ForEach:    "ROW",
		When:       "OLD.updated_at IS DISTINCT FROM NEW.updated_at",
		Func:       fn,
		Args:       []string{"updated_at"},
		Attrs:      []schema.Attr{&schema.Comment{Text: "touch timestamp"}},
	}
	from := &schema.Trigger{Name: "audit", Table: users, ActionTime: "AFTER", Events: []string{"INSERT"}, ForEach: "ROW", Func: fn}
	to := &schema.Trigger{Name: "audit", Table: users, ActionTime: "AFTER", Events: []string{"INSERT", "UPDATE"}, ForEach: "ROW", Func: fn}
	drop := &schema.Trigger{Name: "old", Table: users, ActionTime: "AFTER", Events: []string{"DELETE"}, ForEach: "ROW", Func: fn}
	changes, err := DefaultPlan.PlanChanges(context.Background(), "plan", []schema.Change{
		&schema.AddTrigger{T: add},
		&schema.ModifyTrigger{From: from, To: to},
		&schema.DropTrigger{T: drop},
	})
	require.NoError(t, err)
	require.Len(t, changes.Changes, 5)
	require.Equal(t, `CREATE TRIGGER "touch" BEFORE UPDATE ON "public"."users" FOR EACH ROW WHEN (OLD.updated_at IS DISTINCT FROM NEW.updated_at) EXECUTE FUNCTION "public"."touch_user" ('updated_at')`, changes.Changes[0].Cmd)
	require.Equal(t, `DROP TRIGGER "touch" ON "public"."users"`, changes.Changes[0].Reverse)
	require.Equal(t, `COMMENT ON TRIGGER "touch" ON "public"."users" IS 'touch timestamp'`, changes.Changes[1].Cmd)
	require.Equal(t, `DROP TRIGGER "audit" ON "public"."users"`, changes.Changes[2].Cmd)
	require.Equal(t, `CREATE TRIGGER "audit" AFTER INSERT OR UPDATE ON "public"."users" FOR EACH ROW EXECUTE FUNCTION "public"."touch_user" ()`, changes.Changes[3].Cmd)
	require.Equal(t, `DROP TRIGGER "old" ON "public"."users"`, changes.Changes[4].Cmd)
	require.Equal(t, `CREATE TRIGGER "old" AFTER DELETE ON "public"."users" FOR EACH ROW EXECUTE FUNCTION "public"."touch_user" ()`, changes.Changes[4].Reverse)
}

func TestIndentedPlan(t *testing.T) {
	tests := []struct {
		T   *schema.Table
		Cmd string
	}{
		{
			T: schema.NewTable("t1").
				AddColumns(schema.NewIntColumn("a", "int")),
			Cmd: `CREATE TABLE "t1" (
  "a" integer NOT NULL
)`,
		},
		{
			T: schema.NewTable("t1").
				AddColumns(
					schema.NewIntColumn("a", "int"),
					schema.NewIntColumn("b", "int"),
				),
			Cmd: `CREATE TABLE "t1" (
  "a" integer NOT NULL,
  "b" integer NOT NULL
)`,
		},
		{
			T: schema.NewTable("t1").
				AddColumns(
					schema.NewIntColumn("a", "int"),
					schema.NewIntColumn("b", "int"),
				).
				SetPrimaryKey(
					schema.NewPrimaryKey(schema.NewIntColumn("id", "int")),
				),
			Cmd: `CREATE TABLE "t1" (
  "a" integer NOT NULL,
  "b" integer NOT NULL,
  "id" integer NOT NULL,
  PRIMARY KEY ("id")
)`,
		},
		{
			T: schema.NewTable("t1").
				AddColumns(
					schema.NewIntColumn("a", "int"),
					schema.NewIntColumn("b", "int"),
				).
				AddForeignKeys(
					schema.NewForeignKey("fk1").
						AddColumns(schema.NewIntColumn("a", "int")).
						SetRefTable(schema.NewTable("t2")).
						AddRefColumns(schema.NewIntColumn("a", "int")),
					schema.NewForeignKey("fk2").
						AddColumns(schema.NewIntColumn("a", "int")).
						SetRefTable(schema.NewTable("t2")).
						AddRefColumns(schema.NewIntColumn("a", "int")),
				),
			Cmd: `CREATE TABLE "t1" (
  "a" integer NOT NULL,
  "b" integer NOT NULL,
  CONSTRAINT "fk1" FOREIGN KEY ("a") REFERENCES "t2" ("a"),
  CONSTRAINT "fk2" FOREIGN KEY ("a") REFERENCES "t2" ("a")
)`,
		},
		{
			T: schema.NewTable("t1").
				AddColumns(
					schema.NewIntColumn("a", "int"),
					schema.NewIntColumn("b", "int"),
				).
				SetPrimaryKey(
					schema.NewPrimaryKey(schema.NewIntColumn("id", "int")),
				).
				AddForeignKeys(
					schema.NewForeignKey("fk1").
						AddColumns(schema.NewIntColumn("a", "int")).
						SetRefTable(schema.NewTable("t2")).
						AddRefColumns(schema.NewIntColumn("a", "int")),
					schema.NewForeignKey("fk2").
						AddColumns(schema.NewIntColumn("a", "int")).
						SetRefTable(schema.NewTable("t2")).
						AddRefColumns(schema.NewIntColumn("a", "int")),
				).
				AddChecks(
					schema.NewCheck().SetName("ck1").SetExpr("a > 0"),
					schema.NewCheck().SetName("ck2").SetExpr("a > 0"),
				),
			Cmd: `CREATE TABLE "t1" (
  "a" integer NOT NULL,
  "b" integer NOT NULL,
  "id" integer NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "fk1" FOREIGN KEY ("a") REFERENCES "t2" ("a"),
  CONSTRAINT "fk2" FOREIGN KEY ("a") REFERENCES "t2" ("a"),
  CONSTRAINT "ck1" CHECK (a > 0),
  CONSTRAINT "ck2" CHECK (a > 0)
)`,
		},
	}
	for i, tt := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			db, mk, err := sqlmock.New()
			require.NoError(t, err)
			mock{mk}.version("130000")
			drv, err := Open(db)
			require.NoError(t, err)
			plan, err := drv.PlanChanges(context.Background(), "wantPlan", []schema.Change{&schema.AddTable{T: tt.T}}, func(opts *migrate.PlanOptions) {
				opts.Indent = "  "
			})
			require.NoError(t, err)
			require.Len(t, plan.Changes, 1)
			require.Equal(t, tt.Cmd, plan.Changes[0].Cmd)
		})
	}
}
