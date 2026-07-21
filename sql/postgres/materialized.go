// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package postgres

import (
	"fmt"
	"reflect"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
)

// MaterializedView describes a Postgres materialized view.
type MaterializedView struct {
	schema.Object
	Name    string
	Schema  *schema.Schema
	Def     string
	Columns []*schema.Column
	Indexes []*schema.Index
	Attrs   []schema.Attr
	Deps    []schema.Object
}

// MaterializedViewOptions describes physical and population options of a materialized view.
type MaterializedViewOptions struct {
	schema.Attr
	Unpopulated   bool
	AccessMethod  string
	Tablespace    string
	StorageParams []string
}

// NewMaterializedView returns a new materialized view.
func NewMaterializedView(name, def string) *MaterializedView {
	return &MaterializedView{Name: name, Def: def}
}

// SetSchema sets the parent schema.
func (m *MaterializedView) SetSchema(s *schema.Schema) *MaterializedView {
	m.Schema = s
	return m
}

// SetComment sets the materialized view comment.
func (m *MaterializedView) SetComment(c string) *MaterializedView {
	m.Attrs = append(m.Attrs, &schema.Comment{Text: c})
	return m
}

// AddColumns adds columns to the materialized view.
func (m *MaterializedView) AddColumns(columns ...*schema.Column) *MaterializedView {
	m.Columns = append(m.Columns, columns...)
	return m
}

// AddIndexes adds indexes to the materialized view.
func (m *MaterializedView) AddIndexes(indexes ...*schema.Index) *MaterializedView {
	t := m.table()
	for _, idx := range indexes {
		idx.Table = t
	}
	m.Indexes = append(m.Indexes, indexes...)
	return m
}

// AddDeps adds dependencies to the materialized view.
func (m *MaterializedView) AddDeps(objects ...schema.Object) *MaterializedView {
	m.Deps = append(m.Deps, objects...)
	return m
}

// SpecType returns the spec type.
func (*MaterializedView) SpecType() string { return "materialized_view" }

// SpecName returns the spec name.
func (m *MaterializedView) SpecName() string { return m.Name }

// ObjectDeps returns the objects this materialized view depends on.
func (m *MaterializedView) ObjectDeps() []schema.Object { return m.Deps }

// DependsOn exposes materialized-view replacement ordering to the generic sorter.
func (m *MaterializedView) DependsOn(change, other schema.Change) bool {
	add, ok := change.(*schema.AddObject)
	if !ok || add.O != m {
		return false
	}
	drop, ok := other.(*schema.DropObject)
	if !ok {
		return false
	}
	old, ok := drop.O.(*MaterializedView)
	return ok && sameMaterializedView(m, old) && sqlx.SameSchema(m.Schema, old.Schema)
}

// DependencyOf implements sqlx.Depender.
func (*MaterializedView) DependencyOf(schema.Change, schema.Change) bool { return false }

func (m *MaterializedView) table() *schema.Table {
	t := schema.NewTable(m.Name).SetSchema(m.Schema)
	t.Columns = m.Columns
	t.Indexes = m.Indexes
	for _, idx := range t.Indexes {
		idx.Table = t
	}
	return t
}

func findMaterializedView(s *schema.Schema, name string) (*MaterializedView, bool) {
	o, ok := s.Object(func(o schema.Object) bool {
		m, ok := o.(*MaterializedView)
		return ok && m.Name == name
	})
	if !ok {
		return nil, false
	}
	return o.(*MaterializedView), true
}

func sameMaterializedView(m1, m2 *MaterializedView) bool {
	return m1.Name == m2.Name
}

func materializedViewChanged(m1, m2 *MaterializedView, defaultAccessMethod string) bool {
	return materializedViewRecreate(m1, m2, defaultAccessMethod) ||
		materializedViewIndexesChanged(m1, m2) ||
		commentText(m1.Attrs) != commentText(m2.Attrs)
}

func materializedViewRecreate(m1, m2 *MaterializedView, defaultAccessMethod string) bool {
	return sqlx.BodyDefChanged(m1.Def, m2.Def) ||
		!materializedViewColumnsEqual(m1.Columns, m2.Columns) ||
		!materializedViewOptionsEqual(m1.Attrs, m2.Attrs, defaultAccessMethod)
}

func materializedViewOptionsEqual(a, b []schema.Attr, defaultAccessMethod string) bool {
	var x, y MaterializedViewOptions
	sqlx.Has(a, &x)
	sqlx.Has(b, &y)
	if x.AccessMethod == "" {
		x.AccessMethod = defaultAccessMethod
	}
	if y.AccessMethod == "" {
		y.AccessMethod = defaultAccessMethod
	}
	return reflect.DeepEqual(x, y)
}

func materializedViewIndexesChanged(m1, m2 *MaterializedView) bool {
	if len(m1.Indexes) != len(m2.Indexes) {
		return true
	}
	byName := make(map[string]*schema.Index, len(m2.Indexes))
	for _, idx := range m2.Indexes {
		byName[idx.Name] = idx
	}
	for _, idx := range m1.Indexes {
		if !materializedViewIndexEqual(idx, byName[idx.Name]) {
			return true
		}
	}
	return false
}

func materializedViewIndexChanges(from, to *MaterializedView) []schema.Change {
	var changes []schema.Change
	seen := make(map[string]*schema.Index)
	for _, idx := range to.Indexes {
		seen[idx.Name] = idx
	}
	for _, old := range from.Indexes {
		if idx, ok := seen[old.Name]; !ok {
			changes = append(changes, &schema.DropIndex{I: old})
		} else if !materializedViewIndexEqual(old, idx) {
			changes = append(changes, &schema.DropIndex{I: old}, &schema.AddIndex{I: idx})
		}
	}
	seen = make(map[string]*schema.Index)
	for _, idx := range from.Indexes {
		seen[idx.Name] = idx
	}
	for _, idx := range to.Indexes {
		if _, ok := seen[idx.Name]; !ok {
			changes = append(changes, &schema.AddIndex{I: idx})
		}
	}
	return changes
}

func materializedViewColumnsEqual(a, b []*schema.Column) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			!materializedViewColumnTypeEqual(a[i].Type, b[i].Type) ||
			!reflect.DeepEqual(a[i].Default, b[i].Default) ||
			!reflect.DeepEqual(a[i].Attrs, b[i].Attrs) {
			return false
		}
	}
	return true
}

func materializedViewColumnTypeEqual(a, b *schema.ColumnType) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Null == b.Null && reflect.DeepEqual(a.Type, b.Type)
}

func materializedViewIndexEqual(a, b *schema.Index) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Name != b.Name || a.Unique != b.Unique || !reflect.DeepEqual(a.Attrs, b.Attrs) || len(a.Parts) != len(b.Parts) {
		return false
	}
	for i := range a.Parts {
		if !materializedViewIndexPartEqual(a.Parts[i], b.Parts[i]) {
			return false
		}
	}
	return true
}

func materializedViewIndexPartEqual(a, b *schema.IndexPart) bool {
	if a.SeqNo != b.SeqNo || a.Desc != b.Desc || !reflect.DeepEqual(a.X, b.X) || !reflect.DeepEqual(a.Attrs, b.Attrs) {
		return false
	}
	switch {
	case a.C == nil || b.C == nil:
		return a.C == b.C
	default:
		return a.C.Name == b.C.Name
	}
}

func (s *state) addMaterializedView(src schema.Change, m *MaterializedView) error {
	var o MaterializedViewOptions
	if sqlx.Has(m.Attrs, &o) && o.AccessMethod != "" && s.version != 0 && s.version < 12_00_00 {
		return fmt.Errorf("materialized view %q uses an access method, which requires PostgreSQL 12 or later", m.Name)
	}
	create, drop := s.createDropMaterializedView(m)
	s.append(&migrate.Change{
		Cmd:     create,
		Source:  src,
		Comment: fmt.Sprintf("create materialized view %q", m.Name),
		Reverse: drop,
	})
	if c := (schema.Comment{}); sqlx.Has(m.Attrs, &c) {
		s.append(s.materializedViewComment(src, m, c.Text, ""))
	}
	return s.addMaterializedViewIndexes(src, m)
}

func (s *state) dropMaterializedView(src schema.Change, m *MaterializedView) error {
	create, err := s.createMaterializedViewStmts(m)
	if err != nil {
		return err
	}
	_, drop := s.createDropMaterializedView(m)
	s.append(&migrate.Change{
		Cmd:     drop,
		Source:  src,
		Comment: fmt.Sprintf("drop materialized view %q", m.Name),
		Reverse: create,
	})
	return nil
}

func (s *state) modifyMaterializedView(src schema.Change, from, to *MaterializedView) error {
	if materializedViewRecreate(from, to, s.accessMethod) {
		return fmt.Errorf("materialized view replacement was not expanded before planning")
	}
	t := to.table()
	for _, c := range materializedViewIndexChanges(from, to) {
		switch c := c.(type) {
		case *schema.DropIndex:
			if err := s.dropIndexes(src, t, c); err != nil {
				return err
			}
		case *schema.AddIndex:
			if err := s.addIndexes(src, t, c); err != nil {
				return err
			}
		}
	}
	if change := sqlx.CommentDiff(from.Attrs, to.Attrs); change != nil {
		cfrom, cto, err := commentChange(change)
		if err != nil {
			return err
		}
		s.append(s.materializedViewComment(src, to, cto, cfrom))
	}
	return nil
}

func (s *state) createDropMaterializedView(m *MaterializedView) (string, string) {
	return s.createMaterializedView("CREATE MATERIALIZED VIEW", m), s.Build("DROP MATERIALIZED VIEW").P(s.materializedViewIdent(m)).String()
}

func (s *state) createMaterializedView(cmd string, m *MaterializedView) string {
	b := s.Build(cmd).P(s.materializedViewIdent(m))
	var o MaterializedViewOptions
	if sqlx.Has(m.Attrs, &o) {
		if o.AccessMethod != "" {
			b.P("USING").Ident(o.AccessMethod)
		}
		if len(o.StorageParams) > 0 {
			b.P("WITH").Wrap(func(b *sqlx.Builder) {
				for i, p := range o.StorageParams {
					if i > 0 {
						b.Comma()
					}
					b.P(p)
				}
			})
		}
		if o.Tablespace != "" {
			b.P("TABLESPACE").Ident(o.Tablespace)
		}
	}
	b.P("AS").P(sqlx.TrimViewExtra(m.Def))
	if o.Unpopulated {
		b.P("WITH NO DATA")
	}
	return b.String()
}

func (s *state) createMaterializedViewStmts(m *MaterializedView) ([]string, error) {
	stmts := []string{s.createMaterializedView("CREATE MATERIALIZED VIEW", m)}
	if c := (schema.Comment{}); sqlx.Has(m.Attrs, &c) {
		stmts = append(stmts, s.materializedViewComment(nil, m, c.Text, "").Cmd)
	}
	t := m.table()
	for _, idx := range m.Indexes {
		cmd, _, err := s.createDropIndex(t, &schema.AddIndex{I: idx})
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, cmd)
	}
	return stmts, nil
}

func (s *state) addMaterializedViewIndexes(src schema.Change, m *MaterializedView) error {
	t := m.table()
	for _, idx := range m.Indexes {
		if err := s.addIndexes(src, t, &schema.AddIndex{I: idx}); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) materializedViewComment(src schema.Change, m *MaterializedView, to, from string) *migrate.Change {
	b := s.Build("COMMENT ON MATERIALIZED VIEW").P(s.materializedViewIdent(m)).P("IS")
	return &migrate.Change{
		Cmd:     b.Clone().P(quote(to)).String(),
		Source:  src,
		Comment: fmt.Sprintf("set comment to materialized view: %q", m.Name),
		Reverse: b.Clone().P(quote(from)).String(),
	}
}

func (s *state) materializedViewIdent(m *MaterializedView) string {
	return s.typeIdent(m.Schema, m.Name)
}
