// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"ariga.io/atlas/schemahcl"
	"ariga.io/atlas/sql/internal/specutil"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlspec"

	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
)

type (
	doc struct {
		Tables       []*sqlspec.Table    `spec:"table"`
		Views        []*sqlspec.View     `spec:"view"`
		Materialized []*materializedView `spec:"materialized_view"`
		Schemas      []*sqlspec.Schema   `spec:"schema"`
	}
	materializedView struct {
		Name        string         `spec:",name"`
		Qualifier   string         `spec:",qualifier"`
		Schema      *schemahcl.Ref `spec:"schema"`
		As          cty.Value      `spec:"as"`
		AutoRefresh bool           `spec:"auto_refresh,omitempty"`
		DistStyle   string         `spec:"dist_style,omitempty"`
		DistKey     string         `spec:"dist_key,omitempty"`
		SortKey     []string       `spec:"sort_key,omitempty"`
		schemahcl.DefaultExtension
	}
)

func (m *materializedView) Label() string             { return m.Name }
func (m *materializedView) QualifierLabel() string    { return m.Qualifier }
func (m *materializedView) SetQualifier(q string)     { m.Qualifier = q }
func (m *materializedView) SchemaRef() *schemahcl.Ref { return m.Schema }

// Codec encodes and decodes Redshift Atlas HCL.
type Codec struct {
	State *schemahcl.State
}

// Eval evaluates an Atlas HCL document into a schema or realm.
func (c *Codec) Eval(p *hclparse.Parser, v any, input map[string]cty.Value) error {
	return c.EvalOptions(p, v, &schemahcl.EvalOptions{Variables: input})
}

// EvalOptions decodes an Atlas HCL document with the given options.
func (c *Codec) EvalOptions(p *hclparse.Parser, v any, opts *schemahcl.EvalOptions) error {
	var d doc
	if err := c.State.EvalOptions(p, &d, opts); err != nil {
		return err
	}
	for _, s := range d.Schemas {
		if err := validateSchemaExtra(s); err != nil {
			return err
		}
	}
	switch v := v.(type) {
	case *schema.Realm:
		if err := specutil.Scan(v, &specutil.ScanDoc{Schemas: d.Schemas, Tables: d.Tables, Views: d.Views}, scanFuncs); err != nil {
			return fmt.Errorf("redshift: converting HCL to realm: %w", err)
		}
		if err := convertMaterializedViews(d.Materialized, v); err != nil {
			return err
		}
	case *schema.Schema:
		if len(d.Schemas) != 1 {
			return fmt.Errorf("redshift: expecting document to contain a single schema, got %d", len(d.Schemas))
		}
		r := &schema.Realm{}
		if err := specutil.Scan(r, &specutil.ScanDoc{Schemas: d.Schemas, Tables: d.Tables, Views: d.Views}, scanFuncs); err != nil {
			return fmt.Errorf("redshift: converting HCL to schema: %w", err)
		}
		if err := convertMaterializedViews(d.Materialized, r); err != nil {
			return err
		}
		*v = *r.Schemas[0]
	case schema.Schema, schema.Realm:
		return fmt.Errorf("redshift: Eval expects a pointer: received %[1]T, expected *%[1]T", v)
	default:
		return fmt.Errorf("redshift: unexpected Eval type %T", v)
	}
	return nil
}

// MarshalSpec marshals a schema or realm into Atlas HCL.
func (c *Codec) MarshalSpec(v any) ([]byte, error) {
	switch v := v.(type) {
	case *schema.Schema:
		if err := validateSchemaForMarshal(v); err != nil {
			return nil, err
		}
	case *schema.Realm:
		if len(v.Objects) > 0 {
			return nil, fmt.Errorf("redshift: realm objects are not supported by the HCL codec")
		}
		for _, s := range v.Schemas {
			if err := validateSchemaForMarshal(s); err != nil {
				return nil, err
			}
		}
	}
	d := &doc{}
	appendSchema := func(s *schema.Schema) error {
		spec, err := schemaSpec(s)
		if err != nil {
			return err
		}
		d.Schemas = append(d.Schemas, spec.Schema)
		d.Tables = append(d.Tables, spec.Tables...)
		d.Views = append(d.Views, spec.Views...)
		for _, object := range s.Objects {
			m, ok := object.(*MaterializedView)
			if !ok {
				return fmt.Errorf("redshift: marshaling schema object of type %T is not supported", object)
			}
			mv, err := materializedViewSpec(m)
			if err != nil {
				return err
			}
			d.Materialized = append(d.Materialized, mv)
		}
		return nil
	}
	switch v := v.(type) {
	case *schema.Schema:
		if err := appendSchema(v); err != nil {
			return nil, err
		}
	case *schema.Realm:
		for _, s := range v.Schemas {
			if err := appendSchema(s); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("redshift: unsupported MarshalSpec type %T", v)
	}
	if err := specutil.QualifyObjects(d.Tables); err != nil {
		return nil, err
	}
	if err := specutil.QualifyObjects(d.Views); err != nil {
		return nil, err
	}
	if err := specutil.QualifyObjects(d.Materialized); err != nil {
		return nil, err
	}
	return c.State.MarshalSpec(d)
}

var (
	codec = &Codec{State: schemahcl.New(
		schemahcl.WithTypes("table.column.type", TypeRegistry.Specs()),
		schemahcl.WithScopedEnums("table.dist_style", "AUTO", "EVEN", "KEY", "ALL"),
		schemahcl.WithScopedEnums("table.sort_key.type", "AUTO", "COMPOUND", "INTERLEAVED"),
		schemahcl.WithScopedEnums("table.column.encode", encodings...),
		schemahcl.WithScopedEnums("table.column.identity.generated", "ALWAYS", "BY_DEFAULT"),
		schemahcl.WithScopedEnums("materialized_view.dist_style", "AUTO", "EVEN", "KEY", "ALL"),
		schemahcl.WithScopedEnums("table.foreign_key.on_update", specutil.ReferenceVars...),
		schemahcl.WithScopedEnums("table.foreign_key.on_delete", specutil.ReferenceVars...),
	)}
	// MarshalHCL marshals a schema or realm into an Atlas HCL document.
	MarshalHCL = schemahcl.MarshalerFunc(codec.MarshalSpec)
	// EvalHCL evaluates an Atlas HCL document.
	EvalHCL = schemahcl.EvalFunc(codec.Eval)
	// EvalHCLBytes evaluates an Atlas HCL document from bytes.
	EvalHCLBytes = specutil.HCLBytesFunc(EvalHCL)
	scanFuncs    = &specutil.ScanFuncs{Table: convertTable, View: convertView, ForeignKey: convertForeignKey}
	encodings    = []string{"AZ64", "BYTEDICT", "DELTA", "DELTA32K", "LZO", "MOSTLY8", "MOSTLY16", "MOSTLY32", "RAW", "RUNLENGTH", "TEXT255", "TEXT32K", "ZSTD"}
)

func convertTable(spec *sqlspec.Table, parent *schema.Schema) (*schema.Table, error) {
	if len(spec.Indexes) > 0 {
		return nil, fmt.Errorf("redshift: secondary indexes are not supported; use unique constraints")
	}
	if len(spec.Checks) > 0 {
		return nil, fmt.Errorf("redshift: CHECK constraints are not supported")
	}
	t, err := specutil.Table(spec, parent, convertColumn, convertPrimaryKey, convertIndex, specutil.Check)
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("dist_style"); ok {
		v, err := attr.String()
		if err != nil {
			return nil, fmt.Errorf("redshift: reading dist_style for table %q: %w", t.Name, err)
		}
		t.AddAttrs(&DistributionStyle{V: strings.ToUpper(v)})
	}
	if r, ok := spec.Remain().Resource("sort_key"); ok {
		if err := convertSortKey(r, t); err != nil {
			return nil, err
		}
	}
	for _, r := range spec.Remain().Resources("unique") {
		var sx sqlspec.Index
		if err := r.As(&sx); err != nil {
			return nil, fmt.Errorf("redshift: parsing UNIQUE constraint on table %q: %w", t.Name, err)
		}
		idx, err := specutil.Index(&sx, t)
		if err != nil {
			return nil, err
		}
		idx.SetUnique(true)
		schemahcl.AppendPos(&idx.Attrs, r.Range())
		if err := validateUnique(t, idx); err != nil {
			return nil, err
		}
		t.AddIndexes(idx)
	}
	if err := validateTableExtra(spec, t); err != nil {
		return nil, err
	}
	if err := validateTableAttrs(t); err != nil {
		return nil, err
	}
	return t, nil
}

func convertView(spec *sqlspec.View, parent *schema.Schema) (*schema.View, error) {
	v, err := specutil.View(spec, parent)
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("no_schema_binding"); ok {
		enabled, err := attr.Bool()
		if err != nil {
			return nil, fmt.Errorf("redshift: reading no_schema_binding for view %q: %w", v.Name, err)
		}
		if enabled {
			v.AddAttrs(&NoSchemaBinding{})
		}
	}
	if err := validateViewExtra(spec, v); err != nil {
		return nil, err
	}
	return v, validateViewAttrs(v)
}

func convertMaterializedViews(specs []*materializedView, r *schema.Realm) error {
	bySpec := make(map[*MaterializedView]*materializedView, len(specs))
	for _, spec := range specs {
		schemaName, err := specutil.SchemaName(spec.Schema)
		if err != nil {
			return fmt.Errorf("redshift: extracting schema for materialized view %q: %w", spec.Name, err)
		}
		s, ok := r.Schema(schemaName)
		if !ok {
			return fmt.Errorf("redshift: schema %q was not found for materialized view %q", schemaName, spec.Name)
		}
		if spec.As == cty.NilVal || spec.As.IsNull() || spec.As.Type() != cty.String {
			return fmt.Errorf("redshift: materialized view %q requires a string definition", spec.Name)
		}
		m := NewMaterializedView(spec.Name, spec.As.AsString()).SetSchema(s)
		if spec.AutoRefresh {
			m.AddAttrs(&MaterializedViewOptions{AutoRefresh: true})
		}
		if spec.DistStyle != "" {
			m.AddAttrs(&DistributionStyle{V: strings.ToUpper(spec.DistStyle)})
		}
		names := append([]string(nil), spec.SortKey...)
		if spec.DistKey != "" && !slices.Contains(names, spec.DistKey) {
			names = append(names, spec.DistKey)
		}
		for _, name := range names {
			column := schema.NewColumn(name)
			if name == spec.DistKey {
				column.AddAttrs(&DistributionKey{})
			}
			m.AddColumns(column)
		}
		if len(spec.SortKey) > 0 {
			key := &SortKey{Type: "COMPOUND"}
			for _, name := range spec.SortKey {
				column, _ := materializedColumn(m, name)
				key.Columns = append(key.Columns, column)
			}
			m.AddAttrs(key)
		}
		if attr, ok := spec.Attr("comment"); ok {
			comment, err := attr.String()
			if err != nil {
				return fmt.Errorf("redshift: reading comment for materialized view %q: %w", m.Name, err)
			}
			m.SetComment(comment)
		}
		if err := validateMaterializedViewSpec(spec, m); err != nil {
			return err
		}
		s.AddObjects(m)
		bySpec[m] = spec
	}
	for m, spec := range bySpec {
		if err := convertMaterializedViewDeps(m, spec); err != nil {
			return err
		}
		if materializedOptions(m).AutoRefresh {
			for _, dep := range m.Deps {
				if _, ok := dep.(*MaterializedView); ok {
					return fmt.Errorf("redshift: materialized view %q cannot enable auto_refresh when it depends on another materialized view", m.Name)
				}
			}
		}
	}
	return nil
}

func convertMaterializedViewDeps(m *MaterializedView, spec *materializedView) error {
	attr, ok := spec.Attr("depends_on")
	if !ok {
		return nil
	}
	refs, err := attr.Refs()
	if err != nil {
		return fmt.Errorf("redshift: reading materialized_view.%s.depends_on: %w", m.Name, err)
	}
	for _, ref := range refs {
		path, err := ref.Path()
		if err != nil || len(path) == 0 {
			return fmt.Errorf("redshift: invalid dependency reference for materialized view %q", m.Name)
		}
		schemaName, name, err := specutil.RefName(ref, path[0].T)
		if err != nil {
			return fmt.Errorf("redshift: reading dependency for materialized view %q: %w", m.Name, err)
		}
		s := m.Schema
		if schemaName != "" {
			if m.Schema.Realm == nil {
				return fmt.Errorf("redshift: materialized view %q has no realm for cross-schema dependency", m.Name)
			}
			var ok bool
			if s, ok = m.Schema.Realm.Schema(schemaName); !ok {
				return fmt.Errorf("redshift: dependency schema %q was not found for materialized view %q", schemaName, m.Name)
			}
		}
		switch path[0].T {
		case "table":
			dependency, ok := s.Table(name)
			if !ok {
				return fmt.Errorf("redshift: table %q was not found for materialized view %q", name, m.Name)
			}
			m.AddDeps(dependency)
		case "materialized_view":
			dependency, ok := findMaterializedView(s, name)
			if !ok {
				return fmt.Errorf("redshift: materialized view %q was not found for materialized view %q", name, m.Name)
			}
			m.AddDeps(dependency)
		default:
			return fmt.Errorf("redshift: materialized view %q cannot depend on %s objects", m.Name, path[0].T)
		}
	}
	return nil
}

func materializedViewSpec(m *MaterializedView) (*materializedView, error) {
	if err := validateMaterializedView(m); err != nil {
		return nil, err
	}
	spec := &materializedView{
		Name:        m.Name,
		Schema:      specutil.SchemaRef(m.Schema.Name),
		As:          materializedDefinitionValue(m.Def),
		AutoRefresh: materializedOptions(m).AutoRefresh,
		DistKey:     materializedDistKey(m),
	}
	if style := materializedDistStyle(m); style != "EVEN" {
		spec.DistStyle = style
	}
	if key := materializedSortKey(m); key.Type != "NONE" {
		for _, column := range key.Columns {
			spec.SortKey = append(spec.SortKey, column.Name)
		}
	}
	if comment := viewCommentText(m.Attrs); comment != "" {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", comment))
	}
	if deps := materializedViewDeps(m); deps != nil {
		spec.Extra.Attrs = append(spec.Extra.Attrs, deps)
	}
	return spec, nil
}

func materializedViewDeps(m *MaterializedView) *schemahcl.Attr {
	var refs []*schemahcl.Ref
	for _, dependency := range m.Deps {
		var kind, name string
		var s *schema.Schema
		switch dependency := dependency.(type) {
		case *schema.Table:
			kind, name, s = "table", dependency.Name, dependency.Schema
		case *MaterializedView:
			kind, name, s = "materialized_view", dependency.Name, dependency.Schema
		default:
			continue
		}
		path := []string{name}
		if s != nil && m.Schema != nil && s.Name != m.Schema.Name {
			path = []string{s.Name, name}
		}
		refs = append(refs, schemahcl.BuildRef([]schemahcl.PathIndex{{T: kind, V: path}}))
	}
	if len(refs) == 0 {
		return nil
	}
	return schemahcl.RefsAttr("depends_on", refs...)
}

func materializedDefinitionValue(def string) cty.Value {
	def = sqlspec.MightHeredoc(def)
	if strings.HasPrefix(def, "<<-SQL\n") {
		return schemahcl.RawExprValue(&schemahcl.RawExpr{X: def})
	}
	return cty.StringVal(def)
}

func materializedColumn(m *MaterializedView, name string) (*schema.Column, bool) {
	for _, column := range m.Columns {
		if column.Name == name {
			return column, true
		}
	}
	return nil, false
}

func validateMaterializedViewSpec(spec *materializedView, m *MaterializedView) error {
	for _, attr := range spec.Extra.Attrs {
		switch attr.K {
		case "as", "schema", "comment", "depends_on", "auto_refresh", "dist_style", "dist_key", "sort_key":
		default:
			return fmt.Errorf("redshift: unsupported attribute materialized_view.%s.%s", m.Name, attr.K)
		}
	}
	for _, resource := range spec.Extra.Children {
		if resource.Type != "" {
			return fmt.Errorf("redshift: unsupported block materialized_view.%s.%s", m.Name, resource.Type)
		}
	}
	return validateMaterializedView(m)
}

func validateMaterializedView(m *MaterializedView) error {
	if m.Schema == nil {
		return fmt.Errorf("redshift: materialized view %q has no schema", m.Name)
	}
	if strings.TrimSpace(m.Def) == "" {
		return fmt.Errorf("redshift: materialized view %q has no definition", m.Name)
	}
	for _, attr := range m.Attrs {
		switch attr.(type) {
		case *schema.Comment, *schema.Pos, *MaterializedViewOptions, *DistributionStyle, *SortKey:
		default:
			return fmt.Errorf("redshift: unsupported materialized-view attribute %T", attr)
		}
	}
	style, distKey := materializedDistStyle(m), materializedDistKey(m)
	switch style {
	case "AUTO", "EVEN", "ALL":
		if distKey != "" {
			return fmt.Errorf("redshift: materialized view %q uses DISTSTYLE %s with a DISTKEY", m.Name, style)
		}
	case "KEY":
		if distKey == "" {
			return fmt.Errorf("redshift: materialized view %q uses DISTSTYLE KEY without a DISTKEY", m.Name)
		}
	default:
		return fmt.Errorf("redshift: materialized view %q has unsupported distribution style %q", m.Name, style)
	}
	key := materializedSortKey(m)
	if key.Type != "NONE" && !strings.EqualFold(key.Type, "COMPOUND") {
		return fmt.Errorf("redshift: materialized view %q has unsupported sort-key type %q", m.Name, key.Type)
	}
	if len(key.Columns) > 400 {
		return fmt.Errorf("redshift: materialized view %q has more than 400 sort-key columns", m.Name)
	}
	return nil
}

func convertPrimaryKey(spec *sqlspec.PrimaryKey, t *schema.Table) (*schema.Index, error) {
	idx, err := specutil.PrimaryKey(spec, t)
	if err != nil {
		return nil, err
	}
	idx.SetUnique(true)
	return idx, nil
}

func convertIndex(spec *sqlspec.Index, t *schema.Table) (*schema.Index, error) {
	return specutil.Index(spec, t)
}

func convertForeignKey(_ *sqlspec.ForeignKey, fk *schema.ForeignKey) error {
	if fk.OnUpdate != "" && fk.OnUpdate != schema.NoAction || fk.OnDelete != "" && fk.OnDelete != schema.NoAction {
		return fmt.Errorf("redshift: foreign-key referential actions are not supported")
	}
	return validateForeignKey(fk)
}

func convertColumn(spec *sqlspec.Column, _ *schema.Table) (*schema.Column, error) {
	c, err := specutil.Column(spec, func(spec *sqlspec.Column) (schema.Type, error) {
		return TypeRegistry.Type(spec.Type, spec.Extra.Attrs)
	})
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("encode"); ok {
		v, err := attr.String()
		if err != nil {
			return nil, fmt.Errorf("redshift: reading encode for column %q: %w", c.Name, err)
		}
		c.AddAttrs(&Encoding{Type: strings.ToUpper(v)})
	}
	if attr, ok := spec.Attr("dist_key"); ok {
		v, err := attr.Bool()
		if err != nil {
			return nil, fmt.Errorf("redshift: reading dist_key for column %q: %w", c.Name, err)
		}
		if v {
			c.AddAttrs(&DistributionKey{})
		}
	}
	if r, ok := spec.Remain().Resource("identity"); ok {
		id, err := convertIdentity(r)
		if err != nil {
			return nil, fmt.Errorf("redshift: parsing identity for column %q: %w", c.Name, err)
		}
		c.AddAttrs(id)
	}
	if err := validateColumnExtra(spec, c); err != nil {
		return nil, err
	}
	if err := validateColumnAttrs(c); err != nil {
		return nil, err
	}
	return c, nil
}

func convertIdentity(r *schemahcl.Resource) (*Identity, error) {
	id := &Identity{Generation: "ALWAYS", Seed: 1, Step: 1}
	if attr, ok := r.Attr("generated"); ok {
		v, err := attr.String()
		if err != nil {
			return nil, err
		}
		id.Generation = specutil.FromVar(strings.ToUpper(v))
	}
	if attr, ok := r.Attr("seed"); ok {
		v, err := attr.Int64()
		if err != nil {
			return nil, err
		}
		id.Seed = v
	}
	if attr, ok := r.Attr("step"); ok {
		v, err := attr.Int64()
		if err != nil {
			return nil, err
		}
		id.Step = v
	}
	return id, nil
}

func convertSortKey(r *schemahcl.Resource, t *schema.Table) error {
	var spec struct {
		Type    string           `spec:"type"`
		Columns []*schemahcl.Ref `spec:"columns"`
	}
	if err := r.As(&spec); err != nil {
		return fmt.Errorf("redshift: parsing sort_key for table %q: %w", t.Name, err)
	}
	if spec.Type == "" {
		spec.Type = "COMPOUND"
	}
	k := &SortKey{Type: strings.ToUpper(spec.Type)}
	for _, ref := range spec.Columns {
		c, err := specutil.ColumnByRef(t, ref)
		if err != nil {
			return err
		}
		k.Columns = append(k.Columns, c)
	}
	t.AddAttrs(k)
	return nil
}

func schemaSpec(s *schema.Schema) (*specutil.SchemaSpec, error) {
	return specutil.FromSchema(s, &specutil.SchemaFuncs{Table: tableSpec, View: viewSpec})
}

func viewSpec(v *schema.View) (*sqlspec.View, error) {
	if err := validateViewAttrs(v); err != nil {
		return nil, err
	}
	spec, err := specutil.FromView(v)
	if err != nil {
		return nil, err
	}
	if hasNoSchemaBinding(v.Attrs) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("no_schema_binding", true))
	}
	return spec, nil
}

func tableSpec(t *schema.Table) (*sqlspec.Table, error) {
	if err := validateTableAttrs(t); err != nil {
		return nil, err
	}
	if len(t.Triggers) > 0 {
		return nil, fmt.Errorf("redshift: triggers are not supported")
	}
	spec, err := specutil.FromTable(
		t,
		columnSpec,
		primaryKeySpec,
		uniqueSpec,
		foreignKeySpec,
		specutil.FromCheck,
	)
	if err != nil {
		return nil, err
	}
	if hasChecks(t) {
		return nil, fmt.Errorf("redshift: CHECK constraints are not supported")
	}
	for _, idx := range spec.Indexes {
		spec.Extra.Children = append(spec.Extra.Children, &schemahcl.Resource{
			Type:  "unique",
			Name:  idx.Name,
			Attrs: []*schemahcl.Attr{schemahcl.RefsAttr("columns", idx.Columns...)},
		})
	}
	spec.Indexes = nil
	if d := distStyle(t); d != "AUTO" {
		spec.Extra.Attrs = append(spec.Extra.Attrs, specutil.VarAttr("dist_style", d))
	}
	if k := sortKey(t); strings.ToUpper(k.Type) != "AUTO" {
		refs := make([]*schemahcl.Ref, len(k.Columns))
		for i, c := range k.Columns {
			refs[i] = specutil.ColumnRef(c.Name)
		}
		spec.Extra.Children = append(spec.Extra.Children, &schemahcl.Resource{
			Type: "sort_key",
			Attrs: []*schemahcl.Attr{
				specutil.VarAttr("type", strings.ToUpper(k.Type)),
				schemahcl.RefsAttr("columns", refs...),
			},
		})
	}
	return spec, nil
}

func primaryKeySpec(idx *schema.Index) (*sqlspec.PrimaryKey, error) {
	spec, err := specutil.FromPrimaryKey(idx)
	if err != nil {
		return nil, err
	}
	spec.Name = idx.Name
	return spec, nil
}

func foreignKeySpec(fk *schema.ForeignKey) (*sqlspec.ForeignKey, error) {
	if err := validateForeignKey(fk); err != nil {
		return nil, err
	}
	return specutil.FromForeignKey(fk)
}

func uniqueSpec(idx *schema.Index) (*sqlspec.Index, error) {
	if err := validateUnique(idx.Table, idx); err != nil {
		return nil, err
	}
	return specutil.FromIndex(idx)
}

func columnSpec(c *schema.Column, _ *schema.Table) (*sqlspec.Column, error) {
	if err := validateColumnAttrs(c); err != nil {
		return nil, err
	}
	spec, err := specutil.FromColumn(c, func(t schema.Type) (*sqlspec.Column, error) {
		typ, err := TypeRegistry.Convert(t)
		if err != nil {
			return nil, err
		}
		return &sqlspec.Column{Type: typ}, nil
	})
	if err != nil {
		return nil, err
	}
	var e Encoding
	if sqlx.Has(c.Attrs, &e) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, specutil.VarAttr("encode", strings.ToUpper(e.Type)))
	}
	if hasDistKey(c.Attrs) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("dist_key", true))
	}
	if id, ok := identity(c.Attrs); ok {
		r := &schemahcl.Resource{
			Type: "identity",
			Attrs: []*schemahcl.Attr{
				specutil.VarAttr("generated", specutil.Var(identityGeneration(id.Generation))),
			},
		}
		if id.Seed != 1 {
			r.Attrs = append(r.Attrs, schemahcl.Int64Attr("seed", id.Seed))
		}
		if id.Step != 1 {
			r.Attrs = append(r.Attrs, schemahcl.Int64Attr("step", id.Step))
		}
		spec.Extra.Children = append(spec.Extra.Children, r)
	}
	return spec, nil
}

func validateSchemaExtra(spec *sqlspec.Schema) error {
	for _, attr := range spec.Extra.Attrs {
		if attr.K != "comment" {
			return fmt.Errorf("redshift: unsupported attribute schema.%s.%s", spec.Name, attr.K)
		}
	}
	for _, r := range spec.Extra.Children {
		if r.Type != "" {
			return fmt.Errorf("redshift: unsupported block schema.%s.%s", spec.Name, r.Type)
		}
	}
	return nil
}

func validateSchemaForMarshal(s *schema.Schema) error {
	for _, object := range s.Objects {
		m, ok := object.(*MaterializedView)
		if !ok {
			return fmt.Errorf("redshift: schema %q contains unsupported object %T", s.Name, object)
		}
		if err := validateMaterializedView(m); err != nil {
			return err
		}
	}
	for _, attr := range s.Attrs {
		switch attr.(type) {
		case *schema.Comment, *schema.Pos:
		default:
			return fmt.Errorf("redshift: unsupported schema attribute %T", attr)
		}
	}
	for _, v := range s.Views {
		if err := validateViewAttrs(v); err != nil {
			return err
		}
	}
	return nil
}

func validateViewExtra(spec *sqlspec.View, v *schema.View) error {
	for _, attr := range spec.Extra.Attrs {
		switch attr.K {
		case "comment", "depends_on", "no_schema_binding":
		default:
			return fmt.Errorf("redshift: unsupported attribute view.%s.%s", v.Name, attr.K)
		}
	}
	for _, r := range spec.Extra.Children {
		if r.Type != "" {
			return fmt.Errorf("redshift: unsupported block view.%s.%s", v.Name, r.Type)
		}
	}
	return nil
}

func validateViewAttrs(v *schema.View) error {
	if v.Schema == nil {
		return fmt.Errorf("redshift: view %q has no schema", v.Name)
	}
	if strings.TrimSpace(v.Def) == "" {
		return fmt.Errorf("redshift: view %q has no definition", v.Name)
	}
	for _, attr := range v.Attrs {
		switch attr.(type) {
		case *schema.Comment, *schema.Pos, *NoSchemaBinding:
		default:
			return fmt.Errorf("redshift: unsupported view attribute %T", attr)
		}
	}
	return nil
}

func validateTableExtra(spec *sqlspec.Table, t *schema.Table) error {
	for _, attr := range spec.Extra.Attrs {
		switch attr.K {
		case "comment", "depends_on", "dist_style":
		default:
			return fmt.Errorf("redshift: unsupported attribute table.%s.%s", t.Name, attr.K)
		}
	}
	for _, r := range spec.Extra.Children {
		switch r.Type {
		case "", "sort_key", "unique":
		default:
			return fmt.Errorf("redshift: unsupported block table.%s.%s", t.Name, r.Type)
		}
	}
	return nil
}

func validateColumnExtra(spec *sqlspec.Column, c *schema.Column) error {
	for _, attr := range spec.Extra.Attrs {
		switch attr.K {
		case "comment", "default", "encode", "dist_key":
		default:
			return fmt.Errorf("redshift: unsupported attribute column.%s.%s", c.Name, attr.K)
		}
	}
	for _, r := range spec.Extra.Children {
		switch r.Type {
		case "", "default", "identity":
		default:
			return fmt.Errorf("redshift: unsupported block column.%s.%s", c.Name, r.Type)
		}
	}
	return nil
}

// TypeRegistry contains the Redshift types supported in Atlas HCL.
var TypeRegistry = schemahcl.NewRegistry(
	schemahcl.WithFormatter(FormatType),
	schemahcl.WithParser(ParseType),
	schemahcl.WithSpecs(
		schemahcl.NewTypeSpec("boolean"),
		schemahcl.NewTypeSpec("smallint"),
		schemahcl.NewTypeSpec("integer"),
		schemahcl.NewTypeSpec("bigint"),
		schemahcl.NewTypeSpec("real"),
		schemahcl.AliasTypeSpec("double_precision", "double precision"),
		schemahcl.NewTypeSpec("decimal", schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr(), schemahcl.ScaleTypeAttr())),
		schemahcl.NewTypeSpec("character", schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.AliasTypeSpec("varchar", "character varying", schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.NewTypeSpec("date"),
		schemahcl.AliasTypeSpec("time", "time without time zone"),
		schemahcl.AliasTypeSpec("timetz", "time with time zone"),
		schemahcl.AliasTypeSpec("timestamp", "timestamp without time zone"),
		schemahcl.AliasTypeSpec("timestamptz", "timestamp with time zone"),
		schemahcl.NewTypeSpec("varbyte", schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.NewTypeSpec("geometry"),
		schemahcl.NewTypeSpec("geography"),
		&schemahcl.TypeSpec{Name: "super", T: "super", RType: reflect.TypeOf(OtherType{})},
		schemahcl.NewTypeSpec("hllsketch"),
		schemahcl.AliasTypeSpec("interval_year_to_month", "interval year to month"),
		schemahcl.AliasTypeSpec("interval_day_to_second", "interval day to second"),
	),
)
