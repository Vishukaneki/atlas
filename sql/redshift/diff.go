// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"fmt"
	"strings"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
)

// DefaultDiff provides Redshift schema diffing without a live connection.
var DefaultDiff schema.Differ = &sqlx.Diff{DiffDriver: &diff{}}

type diff struct{}

// distribution describes the complete table distribution state carried by a
// ModifyAttr change. DistributionKey remains a column attribute in the schema
// model, but Redshift alters the style and key as one table-level operation.
type distribution struct {
	schema.Attr
	Style string
	Key   string
}

func (*diff) RealmObjectDiff(from, to *schema.Realm) ([]schema.Change, error) {
	if len(from.Objects)+len(to.Objects) > 0 {
		return nil, fmt.Errorf("redshift: realm objects are not supported")
	}
	return nil, nil
}

func (*diff) SchemaAttrDiff(from, to *schema.Schema) []schema.Change {
	if c := sqlx.CommentDiff(from.Attrs, to.Attrs); c != nil {
		return []schema.Change{c}
	}
	return nil
}

func (*diff) SchemaObjectDiff(from, to *schema.Schema, _ *schema.DiffOptions) ([]schema.Change, error) {
	var changes []schema.Change
	for _, object := range from.Objects {
		current, ok := object.(*MaterializedView)
		if !ok {
			return nil, fmt.Errorf("redshift: diffing schema object %T is not supported", object)
		}
		target, ok := findMaterializedView(to, current.Name)
		if !ok {
			changes = append(changes, &schema.DropObject{O: current})
		} else if materializedViewChanged(current, target) {
			changes = append(changes, &schema.ModifyObject{From: current, To: target})
		}
	}
	for _, object := range to.Objects {
		target, ok := object.(*MaterializedView)
		if !ok {
			return nil, fmt.Errorf("redshift: diffing schema object %T is not supported", object)
		}
		if _, ok := findMaterializedView(from, target.Name); !ok {
			changes = append(changes, &schema.AddObject{O: target})
		}
	}
	return changes, nil
}

func (*diff) AnnotateChanges(changes []schema.Change, _ *schema.DiffOptions) ([]schema.Change, error) {
	annotated := make([]schema.Change, 0, len(changes))
	for _, change := range changes {
		switch c := change.(type) {
		case *schema.AddView:
			if err := validateViewAttrs(c.V); err != nil {
				return nil, err
			}
		case *schema.DropView:
			if err := validateViewAttrs(c.V); err != nil {
				return nil, err
			}
		case *schema.ModifyView:
			if err := validateViewAttrs(c.From); err != nil {
				return nil, err
			}
			if err := validateViewAttrs(c.To); err != nil {
				return nil, err
			}
			// The generic view differ compares all attributes, including HCL
			// source positions. Keep only semantic Redshift view changes.
			if !sqlx.BodyDefChanged(c.From.Def, c.To.Def) && sameViewAttrs(c.From, c.To) {
				continue
			}
		}
		annotated = append(annotated, change)
	}
	return annotated, nil
}

func (*diff) TableAttrDiff(from, to *schema.Table, _ *schema.DiffOptions) ([]schema.Change, error) {
	if err := validateTableAttrs(from); err != nil {
		return nil, err
	}
	if err := validateTableAttrs(to); err != nil {
		return nil, err
	}
	var changes []schema.Change
	if c := sqlx.CommentDiff(from.Attrs, to.Attrs); c != nil {
		changes = append(changes, c)
	}
	if !sameSortKey(sortKey(from), sortKey(to)) {
		changes = append(changes, &schema.ModifyAttr{From: sortKey(from), To: sortKey(to)})
	}
	if f, t := tableDistribution(from), tableDistribution(to); f.Style != t.Style || f.Key != t.Key {
		changes = append(changes, &schema.ModifyAttr{From: f, To: t})
	}
	return changes, nil
}

func (*diff) ColumnChange(_ *schema.Table, from, to *schema.Column, _ *schema.DiffOptions) (schema.Change, error) {
	if err := validateColumnAttrs(from); err != nil {
		return nil, err
	}
	if err := validateColumnAttrs(to); err != nil {
		return nil, err
	}
	var change schema.ChangeKind
	f, err := FormatType(from.Type.Type)
	if err != nil {
		return nil, err
	}
	t, err := FormatType(to.Type.Type)
	if err != nil {
		return nil, err
	}
	if f != t {
		change |= schema.ChangeType
	}
	if from.Type.Null != to.Type.Null {
		change |= schema.ChangeNull
	}
	fd, fok := sqlx.DefaultValue(from)
	td, tok := sqlx.DefaultValue(to)
	if fok != tok || strings.TrimSpace(fd) != strings.TrimSpace(td) {
		change |= schema.ChangeDefault
	}
	if c := sqlx.CommentDiff(from.Attrs, to.Attrs); c != nil {
		change |= schema.ChangeComment
	}
	if encodingChanged(from.Attrs, to.Attrs) {
		change |= schema.ChangeAttr
	}
	if identityChanged(from.Attrs, to.Attrs) {
		change |= schema.ChangeAttr
	}
	if change == schema.NoChange {
		return sqlx.NoChange, nil
	}
	return &schema.ModifyColumn{From: from, To: to, Change: change}, nil
}

func (*diff) IndexAttrChanged(_, _ []schema.Attr) bool            { return false }
func (*diff) IndexPartAttrChanged(_, _ *schema.Index, _ int) bool { return false }
func (*diff) IsGeneratedIndexName(t *schema.Table, idx *schema.Index) bool {
	if !idx.Unique || len(idx.Parts) == 0 {
		return false
	}
	names := make([]string, len(idx.Parts))
	for i, p := range idx.Parts {
		if p.C == nil {
			return false
		}
		names[i] = p.C.Name
	}
	return idx.Name == t.Name+"_"+strings.Join(names, "_")+"_key"
}
func (*diff) ForeignKeyAttrChanged(_, _ []schema.Attr) bool         { return false }
func (*diff) ReferenceChanged(from, to schema.ReferenceOption) bool { return from != to }

func distStyle(t *schema.Table) string {
	var d DistributionStyle
	if sqlx.Has(t.Attrs, &d) && d.V != "" {
		return strings.ToUpper(d.V)
	}
	return "AUTO"
}

func tableDistribution(t *schema.Table) *distribution {
	d := &distribution{Style: distStyle(t)}
	for _, c := range t.Columns {
		if hasDistKey(c.Attrs) {
			d.Key = c.Name
			break
		}
	}
	return d
}

func sortKey(t *schema.Table) *SortKey {
	var k SortKey
	if sqlx.Has(t.Attrs, &k) {
		return &k
	}
	return &SortKey{Type: "AUTO"}
}

func sameSortKey(a, b *SortKey) bool {
	if strings.ToUpper(a.Type) != strings.ToUpper(b.Type) || len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		if a.Columns[i].Name != b.Columns[i].Name {
			return false
		}
	}
	return true
}

func hasChecks(t *schema.Table) bool {
	for _, a := range t.Attrs {
		if _, ok := a.(*schema.Check); ok {
			return true
		}
	}
	return false
}

func hasDistKey(attrs []schema.Attr) bool { return sqlx.Has(attrs, &DistributionKey{}) }

func identity(attrs []schema.Attr) (*Identity, bool) {
	var id Identity
	return &id, sqlx.Has(attrs, &id)
}

func identityChanged(from, to []schema.Attr) bool {
	f, fok := identity(from)
	t, tok := identity(to)
	return fok != tok || fok && (identityGeneration(f.Generation) != identityGeneration(t.Generation) || f.Seed != t.Seed || f.Step != t.Step)
}

func identityGeneration(v string) string {
	if v == "" {
		return "ALWAYS"
	}
	return strings.ToUpper(v)
}

func encodingChanged(from, to []schema.Attr) bool {
	// Omitted desired encoding means ENCODE AUTO. Physical encodings selected
	// by Redshift must not create perpetual drift.
	var t Encoding
	tok := sqlx.Has(to, &t)
	if !tok {
		return false
	}
	return encodingAttrChanged(from, to)
}

func encodingAttrChanged(from, to []schema.Attr) bool {
	var f, t Encoding
	fok, tok := sqlx.Has(from, &f), sqlx.Has(to, &t)
	return fok != tok || fok && !strings.EqualFold(f.Type, t.Type)
}

func hasNoSchemaBinding(attrs []schema.Attr) bool {
	return sqlx.Has(attrs, &NoSchemaBinding{})
}

func sameViewAttrs(from, to *schema.View) bool {
	return viewCommentText(from.Attrs) == viewCommentText(to.Attrs) &&
		hasNoSchemaBinding(from.Attrs) == hasNoSchemaBinding(to.Attrs)
}

func viewCommentText(attrs []schema.Attr) string {
	var comment schema.Comment
	if sqlx.Has(attrs, &comment) {
		return comment.Text
	}
	return ""
}

func materializedViewChanged(from, to *MaterializedView) bool {
	return sqlx.BodyDefChanged(from.Def, to.Def) ||
		viewCommentText(from.Attrs) != viewCommentText(to.Attrs) ||
		materializedOptions(from).AutoRefresh != materializedOptions(to).AutoRefresh ||
		materializedDistStyle(from) != materializedDistStyle(to) ||
		materializedDistKey(from) != materializedDistKey(to) ||
		!sameSortKey(materializedSortKey(from), materializedSortKey(to))
}
