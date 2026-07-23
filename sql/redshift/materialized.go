// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"strings"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
)

// MaterializedView describes a Redshift materialized view.
type MaterializedView struct {
	schema.Object
	Name    string
	Schema  *schema.Schema
	Def     string
	Columns []*schema.Column
	Attrs   []schema.Attr
	Deps    []schema.Object
}

// MaterializedViewOptions contains behavior that is not part of the physical
// relation layout. AUTO REFRESH defaults to NO when this attribute is absent.
type MaterializedViewOptions struct {
	schema.Attr
	AutoRefresh bool
}

// NewMaterializedView returns a materialized view with the given definition.
func NewMaterializedView(name, def string) *MaterializedView {
	return &MaterializedView{Name: name, Def: def}
}

// SetSchema sets the parent schema.
func (m *MaterializedView) SetSchema(s *schema.Schema) *MaterializedView {
	m.Schema = s
	return m
}

// SetComment sets the materialized-view comment.
func (m *MaterializedView) SetComment(text string) *MaterializedView {
	m.Attrs = append(m.Attrs, &schema.Comment{Text: text})
	return m
}

// AddAttrs adds materialized-view attributes.
func (m *MaterializedView) AddAttrs(attrs ...schema.Attr) *MaterializedView {
	m.Attrs = append(m.Attrs, attrs...)
	return m
}

// AddColumns adds result columns.
func (m *MaterializedView) AddColumns(columns ...*schema.Column) *MaterializedView {
	m.Columns = append(m.Columns, columns...)
	return m
}

// AddDeps adds schema objects referenced by the materialized view.
func (m *MaterializedView) AddDeps(objects ...schema.Object) *MaterializedView {
	m.Deps = append(m.Deps, objects...)
	return m
}

// SpecType returns the HCL resource type.
func (*MaterializedView) SpecType() string { return "materialized_view" }

// SpecName returns the materialized-view name.
func (m *MaterializedView) SpecName() string { return m.Name }

// ObjectDeps exposes dependencies to Atlas's generic change sorter.
func (m *MaterializedView) ObjectDeps() []schema.Object { return m.Deps }

// DependsOn keeps a recreated materialized view after the drop of its previous
// incarnation when both changes participate in dependency sorting.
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
	return ok && sameMaterializedView(m, old)
}

// DependencyOf implements sqlx.Depender.
func (*MaterializedView) DependencyOf(schema.Change, schema.Change) bool { return false }

func (m *MaterializedView) table() *schema.Table {
	return &schema.Table{Name: m.Name, Schema: m.Schema, Columns: m.Columns, Attrs: m.Attrs}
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

func sameMaterializedView(a, b *MaterializedView) bool {
	return a.Name == b.Name && sqlx.SameSchema(a.Schema, b.Schema)
}

func materializedOptions(m *MaterializedView) MaterializedViewOptions {
	var options MaterializedViewOptions
	sqlx.Has(m.Attrs, &options)
	return options
}

func materializedDistStyle(m *MaterializedView) string {
	var style DistributionStyle
	if sqlx.Has(m.Attrs, &style) && style.V != "" {
		return strings.ToUpper(style.V)
	}
	return "EVEN"
}

func materializedSortKey(m *MaterializedView) *SortKey {
	var key SortKey
	if sqlx.Has(m.Attrs, &key) {
		return &key
	}
	return &SortKey{Type: "NONE"}
}

func materializedDistKey(m *MaterializedView) string {
	for _, column := range m.Columns {
		if hasDistKey(column.Attrs) {
			return column.Name
		}
	}
	return ""
}
