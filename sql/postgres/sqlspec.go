// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package postgres

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"ariga.io/atlas/schemahcl"
	"ariga.io/atlas/sql/internal/specutil"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/postgres/internal/postgresop"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlspec"

	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
)

type (
	doc struct {
		Tables        []*sqlspec.Table    `spec:"table"`
		Views         []*sqlspec.View     `spec:"view"`
		Materialized  []*materializedView `spec:"materialized_view"`
		Functions     []*function         `spec:"function"`
		Triggers      []*trigger          `spec:"trigger"`
		Enums         []*enum             `spec:"enum"`
		Domains       []*domain           `spec:"domain"`
		Composites    []*composite        `spec:"composite"`
		Sequences     []*sqlspec.Sequence `spec:"sequence"`
		Aggregates    []*aggregate        `spec:"aggregate"`
		Policies      []*policy           `spec:"policy"`
		EventTriggers []*eventTrigger     `spec:"event_trigger"`
		Extensions    []*extension        `spec:"extension"`
		Schemas       []*sqlspec.Schema   `spec:"schema"`
	}

	// Enum holds a specification for an enum type.
	enum struct {
		Name      string         `spec:",name"`
		Qualifier string         `spec:",qualifier"`
		Schema    *schemahcl.Ref `spec:"schema"`
		Values    []string       `spec:"values"`
		schemahcl.DefaultExtension
	}

	// domain holds a specification for a domain type.
	domain struct {
		Name      string           `spec:",name"`
		Qualifier string           `spec:",qualifier"`
		Schema    *schemahcl.Ref   `spec:"schema"`
		Type      *schemahcl.Type  `spec:"type"`
		Null      *bool            `spec:"null"`
		Default   cty.Value        `spec:"default"`
		Checks    []*sqlspec.Check `spec:"check"`
		schemahcl.DefaultExtension
	}

	// composite holds a specification for a composite type.
	composite struct {
		Name      string            `spec:",name"`
		Qualifier string            `spec:",qualifier"`
		Schema    *schemahcl.Ref    `spec:"schema"`
		Fields    []*compositeField `spec:"field"`
		schemahcl.DefaultExtension
	}

	// materializedView holds a specification for a Postgres materialized view.
	materializedView struct {
		Name          string            `spec:",name"`
		Qualifier     string            `spec:",qualifier"`
		Schema        *schemahcl.Ref    `spec:"schema"`
		As            cty.Value         `spec:"as"`
		Columns       []*sqlspec.Column `spec:"column"`
		Indexes       []*sqlspec.Index  `spec:"index"`
		Unpopulated   bool              `spec:"unpopulated,omitempty"`
		AccessMethod  string            `spec:"access_method,omitempty"`
		Tablespace    string            `spec:"tablespace,omitempty"`
		StorageParams []string          `spec:"storage_params,omitempty"`
		schemahcl.DefaultExtension
	}

	// compositeField holds a specification for a field in a composite type.
	// The extension might hold optional attributes such as collation.
	compositeField struct {
		Name string          `spec:",name"`
		Type *schemahcl.Type `spec:"type"`
		schemahcl.DefaultExtension
	}

	// extension holds a specification for a postgres extension.
	// Note, extension names are unique within a realm (database).
	extension struct {
		Name string `spec:",name"`
		// Schema, version and comment are conditionally
		// added to the extension definition.
		schemahcl.DefaultExtension
	}

	// eventTrigger holds a specification for a postgres event trigger.
	// Note, event trigger names are unique within a realm (database).
	eventTrigger struct {
		Name string `spec:",name"`
		// Schema, version and comment are conditionally
		// added to the extension definition.
		schemahcl.DefaultExtension
	}

	// function holds the specification for a Postgres function.
	function struct {
		Name            string         `spec:",name"`
		Qualifier       string         `spec:",qualifier"`
		Schema          *schemahcl.Ref `spec:"schema"`
		Args            string         `spec:"args"`
		Returns         string         `spec:"returns"`
		Language        string         `spec:"language"`
		As              cty.Value      `spec:"as"`
		Volatility      string         `spec:"volatility"`
		SecurityDefiner bool           `spec:"security_definer,omitempty"`
		Strict          bool           `spec:"strict,omitempty"`
		Cost            cty.Value      `spec:"cost"`
		Rows            cty.Value      `spec:"rows"`
		Parallel        string         `spec:"parallel,omitempty"`
		Set             []*functionSet `spec:"set"`
		schemahcl.DefaultExtension
	}

	// functionSet holds the specification for a function SET clause.
	functionSet struct {
		Name  string `spec:",name"`
		Value string `spec:"value"`
		schemahcl.DefaultExtension
	}

	// trigger holds the specification for a Postgres trigger.
	trigger struct {
		Name    string         `spec:",name"`
		On      *schemahcl.Ref `spec:"on"`
		Timing  string         `spec:"timing"`
		Events  []string       `spec:"events"`
		Each    string         `spec:"each"`
		Execute *schemahcl.Ref `spec:"execute"`
		Args    []string       `spec:"args,omitempty"`
		When    string         `spec:"when,omitempty"`
		Enabled string         `spec:"enabled,omitempty"`
		schemahcl.DefaultExtension
	}

	// aggregate holds the specification for an aggregation function.
	aggregate struct {
		Name      string         `spec:",name"`
		Qualifier string         `spec:",qualifier"`
		Schema    *schemahcl.Ref `spec:"schema"`
		Args      []*funcArg     `spec:"arg"`
		// state_type, state_func and rest of the attributes
		// are appended after the function arguments.
		schemahcl.DefaultExtension
	}

	// funcArg holds the specification for a function argument.
	funcArg struct {
		Name    string          `spec:",name"`
		Type    *schemahcl.Type `spec:"type"`
		Default cty.Value       `spec:"default"`
		schemahcl.DefaultExtension
	}

	// Policy defines row-level security policy for a table.
	// See: https://www.postgresql.org/docs/current/view-pg-policies.html.
	policy struct {
		Name string         `spec:",name"`
		On   *schemahcl.Ref `spec:"on"`
		// Rest of the attributes are appended after the table reference.
		schemahcl.DefaultExtension
	}
)

// merge merges the doc d1 into d.
func (d *doc) merge(d1 *doc) {
	d.Enums = append(d.Enums, d1.Enums...)
	d.Tables = append(d.Tables, d1.Tables...)
	d.Views = append(d.Views, d1.Views...)
	d.Materialized = append(d.Materialized, d1.Materialized...)
	d.Functions = append(d.Functions, d1.Functions...)
	d.Triggers = append(d.Triggers, d1.Triggers...)
	d.Domains = append(d.Domains, d1.Domains...)
	d.Composites = append(d.Composites, d1.Composites...)
	d.Schemas = append(d.Schemas, d1.Schemas...)
	d.Aggregates = append(d.Aggregates, d1.Aggregates...)
	d.Sequences = append(d.Sequences, d1.Sequences...)
	d.Extensions = append(d.Extensions, d1.Extensions...)
	d.Policies = append(d.Policies, d1.Policies...)
	d.EventTriggers = append(d.EventTriggers, d1.EventTriggers...)
}

func (d *doc) ScanDoc() *specutil.ScanDoc {
	return &specutil.ScanDoc{
		Schemas: d.Schemas,
		Tables:  d.Tables,
		Views:   d.Views,
	}
}

// Label returns the defaults label used for the enum resource.
func (e *enum) Label() string { return e.Name }

// QualifierLabel returns the qualifier label used for the enum resource, if any.
func (e *enum) QualifierLabel() string { return e.Qualifier }

// SetQualifier sets the qualifier label used for the enum resource.
func (e *enum) SetQualifier(q string) { e.Qualifier = q }

// SchemaRef returns the schema reference for the enum.
func (e *enum) SchemaRef() *schemahcl.Ref { return e.Schema }

// Label returns the defaults label used for the domain resource.
func (d *domain) Label() string { return d.Name }

// QualifierLabel returns the qualifier label used for the domain resource, if any.
func (d *domain) QualifierLabel() string { return d.Qualifier }

// SetQualifier sets the qualifier label used for the domain resource.
func (d *domain) SetQualifier(q string) { d.Qualifier = q }

// SchemaRef returns the schema reference for the domain.
func (d *domain) SchemaRef() *schemahcl.Ref { return d.Schema }

// Label returns the defaults label used for the composite resource.
func (c *composite) Label() string { return c.Name }

// QualifierLabel returns the qualifier label used for the composite resource, if any.
func (c *composite) QualifierLabel() string { return c.Qualifier }

// SetQualifier sets the qualifier label used for the composite resource.
func (c *composite) SetQualifier(q string) { c.Qualifier = q }

// SchemaRef returns the schema reference for the composite.
func (c *composite) SchemaRef() *schemahcl.Ref { return c.Schema }

// Label returns the defaults label used for the materialized_view resource.
func (m *materializedView) Label() string { return m.Name }

// QualifierLabel returns the qualifier label used for the materialized_view resource, if any.
func (m *materializedView) QualifierLabel() string { return m.Qualifier }

// SetQualifier sets the qualifier label used for the materialized_view resource.
func (m *materializedView) SetQualifier(q string) { m.Qualifier = q }

// SchemaRef returns the schema reference for the materialized view.
func (m *materializedView) SchemaRef() *schemahcl.Ref { return m.Schema }

// Label returns the defaults label used for the aggregate resource.
func (a *aggregate) Label() string { return a.Name }

// QualifierLabel returns the qualifier label used for the aggregate resource, if any.
func (a *aggregate) QualifierLabel() string { return a.Qualifier }

// SetQualifier sets the qualifier label used for the aggregate resource.
func (a *aggregate) SetQualifier(q string) { a.Qualifier = q }

// SchemaRef returns the schema reference for the aggregate.
func (a *aggregate) SchemaRef() *schemahcl.Ref { return a.Schema }

// Label returns the defaults label used for the function resource.
func (f *function) Label() string { return f.Name }

// QualifierLabel returns the qualifier label used for the function resource, if any.
func (f *function) QualifierLabel() string { return f.Qualifier }

// SetQualifier sets the qualifier label used for the function resource.
func (f *function) SetQualifier(q string) { f.Qualifier = q }

// SchemaRef returns the schema reference for the function.
func (f *function) SchemaRef() *schemahcl.Ref { return f.Schema }

func init() {
	schemahcl.Register("enum", &enum{})
	schemahcl.Register("function", &function{})
	schemahcl.Register("trigger", &trigger{})
	schemahcl.Register("materialized_view", &materializedView{})
	schemahcl.Register("domain", &domain{})
	schemahcl.Register("policy", &policy{})
	schemahcl.Register("composite", &composite{})
	schemahcl.Register("aggregate", &aggregate{})
	schemahcl.Register("extension", &extension{})
	schemahcl.Register("event_trigger", &eventTrigger{})
}

// Codec for schemahcl.
type Codec struct {
	State *schemahcl.State
}

// Eval evaluates an Atlas DDL document into v using the input.
func (c *Codec) Eval(p *hclparse.Parser, v any, input map[string]cty.Value) error {
	return c.EvalOptions(p, v, &schemahcl.EvalOptions{Variables: input})
}

// EvalOptions decodes the HCL with the given options.
func (c *Codec) EvalOptions(p *hclparse.Parser, v any, opts *schemahcl.EvalOptions) error {
	switch v := v.(type) {
	case *schema.Realm:
		var d doc
		if err := c.State.EvalOptions(p, &d, opts); err != nil {
			return err
		}
		if err := specutil.Scan(v, d.ScanDoc(), scanFuncs); err != nil {
			return fmt.Errorf("specutil: failed converting to *schema.Realm: %w", err)
		}
		if err := convertTypes(&d, v); err != nil {
			return err
		}
		if err := convertAggregate(&d, v); err != nil {
			return err
		}
		if err := convertFunctions(d.Functions, v); err != nil {
			return err
		}
		if err := convertMaterializedViews(d.Materialized, v); err != nil {
			return err
		}
		if err := convertTriggers(d.Triggers, v); err != nil {
			return err
		}
		if err := convertSequences(d.Tables, d.Sequences, v); err != nil {
			return err
		}
		if err := convertPolicies(d.Tables, d.Policies, v); err != nil {
			return err
		}
		if err := convertExtensions(d.Extensions, v); err != nil {
			return err
		}
		if err := convertEventTriggers(d.EventTriggers, v); err != nil {
			return err
		}
		if err := normalizeRealm(v); err != nil {
			return err
		}
	case *schema.Schema:
		var d doc
		if err := c.State.EvalOptions(p, &d, opts); err != nil {
			return err
		}
		if len(d.Schemas) != 1 {
			return fmt.Errorf("specutil: expecting document to contain a single schema, got %d", len(d.Schemas))
		}
		r := &schema.Realm{}
		if err := specutil.Scan(r, d.ScanDoc(), scanFuncs); err != nil {
			return err
		}
		if err := convertTypes(&d, r); err != nil {
			return err
		}
		if err := convertAggregate(&d, r); err != nil {
			return err
		}
		if err := convertFunctions(d.Functions, r); err != nil {
			return err
		}
		if err := convertMaterializedViews(d.Materialized, r); err != nil {
			return err
		}
		if err := convertTriggers(d.Triggers, r); err != nil {
			return err
		}
		if err := convertSequences(d.Tables, d.Sequences, r); err != nil {
			return err
		}
		if err := convertPolicies(d.Tables, d.Policies, r); err != nil {
			return err
		}
		// Extensions are skipped in schema scope.
		if err := normalizeRealm(r); err != nil {
			return err
		}
		*v = *r.Schemas[0]
	case schema.Schema, schema.Realm:
		return fmt.Errorf("postgres: Eval expects a pointer: received %[1]T, expected *%[1]T", v)
	default:
		return fmt.Errorf("postgres: unexpected type %T", v)
	}
	return nil
}

// MarshalSpec marshals v into an Atlas DDL document using a schemahcl.Marshaler.
func (c *Codec) MarshalSpec(v any) ([]byte, error) {
	var d doc
	switch rv := v.(type) {
	case *schema.Schema:
		d1, err := schemaSpec(rv)
		if err != nil {
			return nil, fmt.Errorf("specutil: failed converting schema to spec: %w", err)
		}
		d.merge(d1)
	case *schema.Realm:
		for _, s := range rv.Schemas {
			d1, err := schemaSpec(s)
			if err != nil {
				return nil, fmt.Errorf("specutil: failed converting schema to spec: %w", err)
			}
			d.merge(d1)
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
		if err := specutil.QualifyObjects(d.Functions); err != nil {
			return nil, err
		}
		if err := specutil.QualifyObjects(d.Aggregates); err != nil {
			return nil, err
		}
		if err := specutil.QualifyObjects(d.Enums); err != nil {
			return nil, err
		}
		if err := specutil.QualifyObjects(d.Domains); err != nil {
			return nil, err
		}
		if err := specutil.QualifyObjects(d.Composites); err != nil {
			return nil, err
		}
		if err := specutil.QualifyObjects(d.Sequences); err != nil {
			return nil, err
		}
		if err := specutil.QualifyReferences(d.Tables, rv); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("specutil: failed marshaling spec. %T is not supported", v)
	}
	return c.State.MarshalSpec(&d)
}

var (
	codec = &Codec{
		State: schemahcl.New(append(specOptions,
			schemahcl.WithTypes("table.column.type", TypeRegistry.Specs()),
			schemahcl.WithTypes("materialized_view.column.type", TypeRegistry.Specs()),
			schemahcl.WithTypes("domain.type", TypeRegistry.Specs()),
			schemahcl.WithScopedEnums("table.index.type", IndexTypeBTree, IndexTypeBRIN, IndexTypeHash, IndexTypeGIN, IndexTypeGiST, "GiST", IndexTypeSPGiST, "SPGiST"),
			schemahcl.WithScopedEnums("table.partition.type", PartitionTypeRange, PartitionTypeList, PartitionTypeHash),
			schemahcl.WithScopedEnums("table.column.identity.generated", GeneratedTypeAlways, GeneratedTypeByDefault),
			schemahcl.WithScopedEnums("table.column.as.type", "STORED", "VIRTUAL"),
			schemahcl.WithScopedEnums("table.foreign_key.on_update", specutil.ReferenceVars...),
			schemahcl.WithScopedEnums("table.foreign_key.on_delete", specutil.ReferenceVars...),
			schemahcl.WithScopedEnums("table.index.on.ops", func() (ops []string) {
				for _, op := range postgresop.Classes {
					ops = append(ops, op.Name)
				}
				return ops
			}()...))...,
		),
	}
	// MarshalHCL marshals v into an Atlas HCL DDL document.
	MarshalHCL = schemahcl.MarshalerFunc(codec.MarshalSpec)
	// EvalHCL implements the schemahcl.Evaluator interface.
	EvalHCL = schemahcl.EvalFunc(codec.Eval)
	// EvalHCLBytes is a helper that evaluates an HCL document from a byte slice instead
	// of from an hclparse.Parser instance.
	EvalHCLBytes = specutil.HCLBytesFunc(codec)
)

// convertTable converts a sqlspec.Table to a schema.Table. Table conversion is done without converting
// ForeignKeySpecs into ForeignKeys, as the target tables do not necessarily exist in the schema
// at this point. Instead, the linking is done by the convertSchema function.
func convertTable(spec *sqlspec.Table, parent *schema.Schema) (*schema.Table, error) {
	t, err := specutil.Table(spec, parent, convertColumn, convertPK, convertIndex, convertCheck)
	if err != nil {
		return nil, err
	}
	if err := convertUnique(spec.Extra, t); err != nil {
		return nil, err
	}
	if err := convertExclude(spec.Extra, t); err != nil {
		return nil, err
	}
	if err := convertPartition(spec.Extra, t); err != nil {
		return nil, err
	}
	if err := convertTableAttrs(spec, t); err != nil {
		return nil, err
	}
	return t, nil
}

func convertForeignKey(spec *sqlspec.ForeignKey, fk *schema.ForeignKey) error {
	if attr, ok := spec.Attr("not_valid"); ok {
		v, err := attr.Bool()
		if err != nil {
			return err
		}
		if v {
			fk.Attrs = append(fk.Attrs, &NotValid{})
		}
	}
	return nil
}

func convertCheck(spec *sqlspec.Check) (*schema.Check, error) {
	c, err := specutil.Check(spec)
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("not_valid"); ok {
		v, err := attr.Bool()
		if err != nil {
			return nil, err
		}
		if v {
			c.Attrs = append(c.Attrs, &NotValid{})
		}
	}
	return c, nil
}

// convertUnique converts the unique constraints into indexes.
func convertUnique(spec schemahcl.Resource, t *schema.Table) error {
	rs := spec.Resources("unique")
	for _, r := range rs {
		var sx sqlspec.Index
		if err := r.As(&sx); err != nil {
			return fmt.Errorf("parse %s.unique constraint: %w", t.Name, err)
		}
		idx, err := convertIndex(&sx, t)
		if err != nil {
			return err
		}
		idx.SetUnique(true).AddAttrs(UniqueConstraint(sx.Name))
		t.AddIndexes(idx)
	}
	return nil
}

// convertPartition converts and appends the partition block into the table attributes if exists.
func convertPartition(spec schemahcl.Resource, table *schema.Table) error {
	r, ok := spec.Resource("partition")
	if !ok {
		return nil
	}
	var p struct {
		Type    string           `spec:"type"`
		Columns []*schemahcl.Ref `spec:"columns"`
		Parts   []*struct {
			Expr   string         `spec:"expr"`
			Column *schemahcl.Ref `spec:"column"`
		} `spec:"by"`
	}
	if err := r.As(&p); err != nil {
		return fmt.Errorf("parsing %s.partition: %w", table.Name, err)
	}
	if p.Type == "" {
		return fmt.Errorf("missing attribute %s.partition.type", table.Name)
	}
	key := &Partition{T: p.Type}
	switch n, m := len(p.Columns), len(p.Parts); {
	case n == 0 && m == 0:
		return fmt.Errorf("missing columns or expressions for %s.partition", table.Name)
	case n > 0 && m > 0:
		return fmt.Errorf(`multiple definitions for %s.partition, use "columns" or "by"`, table.Name)
	case n > 0:
		for _, r := range p.Columns {
			c, err := specutil.ColumnByRef(table, r)
			if err != nil {
				return err
			}
			key.Parts = append(key.Parts, &PartitionPart{C: c})
		}
	case m > 0:
		for i, p := range p.Parts {
			switch {
			case p.Column == nil && p.Expr == "":
				return fmt.Errorf("missing column or expression for %s.partition.by at position %d", table.Name, i)
			case p.Column != nil && p.Expr != "":
				return fmt.Errorf("multiple definitions for  %s.partition.by at position %d", table.Name, i)
			case p.Column != nil:
				c, err := specutil.ColumnByRef(table, p.Column)
				if err != nil {
					return err
				}
				key.Parts = append(key.Parts, &PartitionPart{C: c})
			case p.Expr != "":
				key.Parts = append(key.Parts, &PartitionPart{X: &schema.RawExpr{X: p.Expr}})
			}
		}
	}
	table.AddAttrs(key)
	return nil
}

// fromPartition returns the resource spec for representing the partition block.
func fromPartition(p Partition) *schemahcl.Resource {
	key := &schemahcl.Resource{
		Type: "partition",
		Attrs: []*schemahcl.Attr{
			specutil.VarAttr("type", strings.ToUpper(specutil.Var(p.T))),
		},
	}
	columns, ok := func() ([]*schemahcl.Ref, bool) {
		parts := make([]*schemahcl.Ref, 0, len(p.Parts))
		for _, p := range p.Parts {
			if p.C == nil {
				return nil, false
			}
			parts = append(parts, specutil.ColumnRef(p.C.Name))
		}
		return parts, true
	}()
	if ok {
		key.Attrs = append(key.Attrs, schemahcl.RefsAttr("columns", columns...))
		return key
	}
	for _, p := range p.Parts {
		part := &schemahcl.Resource{Type: "by"}
		switch {
		case p.C != nil:
			part.Attrs = append(part.Attrs, schemahcl.RefAttr("column", specutil.ColumnRef(p.C.Name)))
		case p.X != nil:
			part.Attrs = append(part.Attrs, schemahcl.StringAttr("expr", p.X.(*schema.RawExpr).X))
		}
		key.Children = append(key.Children, part)
	}
	return key
}

// convertColumn converts a sqlspec.Column into a schema.Column.
func convertColumn(spec *sqlspec.Column, _ *schema.Table) (*schema.Column, error) {
	if err := fixDefaultQuotes(spec); err != nil {
		return nil, err
	}
	c, err := specutil.Column(spec, convertColumnType)
	if err != nil {
		return nil, err
	}
	if r, ok := spec.Extra.Resource("identity"); ok {
		id, err := convertIdentity(r)
		if err != nil {
			return nil, err
		}
		c.Attrs = append(c.Attrs, id)
	}
	if err := specutil.ConvertGenExpr(spec.Remain(), c, generatedType); err != nil {
		return nil, err
	}
	return c, nil
}

func convertIdentity(r *schemahcl.Resource) (*Identity, error) {
	var spec struct {
		Generation string `spec:"generated"`
		Start      int64  `spec:"start"`
		Increment  int64  `spec:"increment"`
	}
	if err := r.As(&spec); err != nil {
		return nil, err
	}
	id := &Identity{Generation: specutil.FromVar(spec.Generation), Sequence: &Sequence{}}
	if spec.Start != 0 {
		id.Sequence.Start = spec.Start
	}
	if spec.Increment != 0 {
		id.Sequence.Increment = spec.Increment
	}
	return id, nil
}

// fixDefaultQuotes fixes the quotes on the Default field to be single quotes
// instead of double quotes.
func fixDefaultQuotes(spec *sqlspec.Column) error {
	if a, ok := spec.Attr("default"); ok {
		if a.V.Type() != cty.String {
			return nil
		}
		if s := a.V.AsString(); sqlx.IsQuoted(s, '"') {
			uq, err := strconv.Unquote(s)
			if err != nil {
				return err
			}
			s = "'" + uq + "'"
			a.V = cty.StringVal(s)
		}
	}
	return nil
}

// convertPK converts a sqlspec.PrimaryKey into a schema.Index.
func convertPK(spec *sqlspec.PrimaryKey, parent *schema.Table) (*schema.Index, error) {
	idx, err := specutil.PrimaryKey(spec, parent)
	if err != nil {
		return nil, err
	}
	if err := convertIndexPK(spec, parent, idx); err != nil {
		return nil, err
	}
	return idx, nil
}

// convertIndex converts a sqlspec.Index into a schema.Index.
func convertIndex(spec *sqlspec.Index, t *schema.Table) (*schema.Index, error) {
	idx, err := specutil.Index(spec, t, convertPart)
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("type"); ok {
		t, err := attr.String()
		if err != nil {
			return nil, err
		}
		idx.Attrs = append(idx.Attrs, &IndexType{T: strings.ToUpper(t)})
	}
	if attr, ok := spec.Attr("where"); ok {
		p, err := attr.String()
		if err != nil {
			return nil, err
		}
		idx.Attrs = append(idx.Attrs, &IndexPredicate{P: p})
	}
	if attr, ok := spec.Attr("nulls_distinct"); ok {
		v, err := attr.Bool()
		if err != nil {
			return nil, err
		}
		idx.Attrs = append(idx.Attrs, &IndexNullsDistinct{V: v})
	}
	if err := convertIndexPK(spec, t, idx); err != nil {
		return nil, err
	}
	return idx, nil
}

// convertIndexPK converts the index parameters shared between primary and secondary indexes.
func convertIndexPK(spec specutil.Attrer, t *schema.Table, idx *schema.Index) error {
	var storage IndexStorageParams
	var hasStorage bool
	if attr, ok := spec.Attr("page_per_range"); ok {
		p, err := attr.Int64()
		if err != nil {
			return err
		}
		storage.PagesPerRange = p
		hasStorage = true
	}
	if attr, ok := spec.Attr("auto_summarize"); ok {
		v, err := attr.Bool()
		if err != nil {
			return err
		}
		storage.AutoSummarize = v
		hasStorage = true
	}
	if hasStorage {
		idx.Attrs = append(idx.Attrs, &storage)
	}
	if attr, ok := spec.Attr("include"); ok {
		refs, err := attr.Refs()
		if err != nil {
			return err
		}
		if len(refs) == 0 {
			return fmt.Errorf("unexpected empty INCLUDE in index %q definition", idx.Name)
		}
		include := make([]*schema.Column, len(refs))
		for i, r := range refs {
			if include[i], err = specutil.ColumnByRef(t, r); err != nil {
				return err
			}
		}
		idx.Attrs = append(idx.Attrs, &IndexInclude{Columns: include})
	}
	return nil
}

func convertPart(spec *sqlspec.IndexPart, part *schema.IndexPart) error {
	switch opc, ok := spec.Attr("ops"); {
	case !ok:
	case opc.IsRawExpr():
		expr, err := opc.RawExpr()
		if err != nil {
			return err
		}
		var op IndexOpClass
		if err := op.UnmarshalText([]byte(expr.X)); err != nil {
			return fmt.Errorf("unexpected index.on.ops expression %q: %w", expr.X, err)
		}
		if op.Name != "" {
			part.Attrs = append(part.Attrs, &op)
		}
	case opc.IsRef():
		name, err := opc.Ref()
		if err != nil {
			return err
		}
		part.Attrs = append(part.Attrs, &IndexOpClass{Name: name})
	default:
		name, err := opc.String()
		if err != nil {
			return err
		}
		part.Attrs = append(part.Attrs, &IndexOpClass{Name: name})
	}
	// The following attributes are mutually exclusive.
	if nulls, ok := spec.Attr("nulls_last"); ok {
		b, err := nulls.Bool()
		if err != nil {
			return err
		}
		if b {
			at := sqlx.AttrOr(part.Attrs, &IndexColumnProperty{})
			at.NullsLast = true
			schema.ReplaceOrAppend(&part.Attrs, at)
		}
	}
	if nulls, ok := spec.Attr("nulls_first"); ok {
		b, err := nulls.Bool()
		if err != nil {
			return err
		}
		if b {
			at := sqlx.AttrOr(part.Attrs, &IndexColumnProperty{})
			at.NullsFirst = true
			schema.ReplaceOrAppend(&part.Attrs, at)
		}
	}
	return nil
}

const defaultTimePrecision = 6

// convertColumnType converts a sqlspec.Column into a concrete Postgres schema.Type.
func convertColumnType(spec *sqlspec.Column) (schema.Type, error) {
	typ, err := TypeRegistry.Type(spec.Type, spec.Extra.Attrs)
	if err != nil {
		return nil, err
	}
	// Handle default values for time precision types.
	if t, ok := typ.(*schema.TimeType); ok && strings.HasPrefix(t.T, "time") {
		if _, ok := attr(spec.Type, "precision"); !ok {
			p := defaultTimePrecision
			t.Precision = &p
		}
	}
	return typ, nil
}

// enumName extracts the name of the referenced Enum from the reference string.
func enumName(ref *schemahcl.Type) (string, error) {
	s := strings.Split(ref.T, "$enum.")
	if len(s) != 2 {
		return "", fmt.Errorf("postgres: failed to extract enum name from %q", ref.T)
	}
	return s[1], nil
}

// domainName extracts the name of the referenced Domain from the reference string.
func domainName(ref *schemahcl.Type) (string, error) {
	s := strings.Split(ref.T, "$domain.")
	if len(s) != 2 {
		return "", fmt.Errorf("postgres: failed to extract domain name from %q", ref.T)
	}
	return s[1], nil
}

// schemaSpec converts from a concrete Postgres schema to Atlas specification.
func schemaSpec(s *schema.Schema) (*doc, error) {
	spec, err := specutil.FromSchema(s, specFuncs)
	if err != nil {
		return nil, err
	}
	d := &doc{
		Tables:     spec.Tables,
		Views:      spec.Views,
		Functions:  make([]*function, 0, len(s.Objects)),
		Triggers:   make([]*trigger, 0),
		Schemas:    []*sqlspec.Schema{spec.Schema},
		Enums:      make([]*enum, 0, len(s.Objects)),
		Domains:    make([]*domain, 0, len(s.Objects)),
		Composites: make([]*composite, 0, len(s.Objects)),
	}
	if err := objectSpec(d, spec, s); err != nil {
		return nil, err
	}
	for _, t := range s.Tables {
		for _, tr := range t.Triggers {
			d.Triggers = append(d.Triggers, triggerSpec(tr))
		}
	}
	return d, nil
}

// convertView converts a sqlspec.View to a schema.View.
func convertView(spec *sqlspec.View, parent *schema.Schema) (*schema.View, error) {
	v, err := specutil.View(spec, parent)
	if err != nil {
		return nil, err
	}
	if err := convertViewOptions(spec, v); err != nil {
		return nil, err
	}
	return v, nil
}

// viewSpec converts from a concrete Postgres schema.View to an Atlas specification.
func viewSpec(v *schema.View) (*sqlspec.View, error) {
	spec, err := specutil.FromView(v)
	if err != nil {
		return nil, err
	}
	if o := (ViewOptions{}); sqlx.Has(v.Attrs, &o) {
		if o.SecurityBarrier {
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("security_barrier", true))
		}
		if o.SecurityInvoker {
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("security_invoker", true))
		}
		if o.CheckOption != "" {
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("check_option", o.CheckOption))
		}
	}
	return spec, nil
}

func convertViewOptions(spec *sqlspec.View, v *schema.View) error {
	var opts ViewOptions
	if attr, ok := spec.Attr("security_barrier"); ok {
		b, err := attr.Bool()
		if err != nil {
			return err
		}
		opts.SecurityBarrier = b
	}
	if attr, ok := spec.Attr("security_invoker"); ok {
		b, err := attr.Bool()
		if err != nil {
			return err
		}
		opts.SecurityInvoker = b
	}
	if attr, ok := spec.Attr("check_option"); ok {
		s, err := attr.String()
		if err != nil {
			return err
		}
		opts.CheckOption = s
	}
	if opts.SecurityBarrier || opts.SecurityInvoker || opts.CheckOption != "" {
		v.Attrs = append(v.Attrs, &opts)
	}
	return nil
}

func convertFunctions(specs []*function, r *schema.Realm) error {
	for _, spec := range specs {
		name, err := specutil.SchemaName(spec.Schema)
		if err != nil {
			return fmt.Errorf("cannot extract schema name for function %q: %w", spec.Name, err)
		}
		s, ok := r.Schema(name)
		if !ok {
			return fmt.Errorf("schema %q not found for function %q", name, spec.Name)
		}
		if spec.As == cty.NilVal || spec.As.IsNull() {
			return fmt.Errorf("missing body for function %q", spec.Name)
		}
		if spec.As.Type() != cty.String {
			return fmt.Errorf("unsupported body type for function %q: %s", spec.Name, spec.As.Type().FriendlyName())
		}
		f := &Function{
			Name:            spec.Name,
			Schema:          s,
			Args:            spec.Args,
			Returns:         spec.Returns,
			Lang:            spec.Language,
			Body:            spec.As.AsString(),
			Volatility:      strings.ToUpper(spec.Volatility),
			SecurityDefiner: spec.SecurityDefiner,
			Strict:          spec.Strict,
			Parallel:        strings.ToUpper(spec.Parallel),
		}
		if f.Volatility == "" {
			f.Volatility = "VOLATILE"
		}
		if cost, ok, err := optionalFloat(spec.Cost); err != nil {
			return err
		} else if ok && cost != defaultFunctionCost(f.Lang) {
			f.Cost = &cost
		}
		if rows, ok, err := optionalFloat(spec.Rows); err != nil {
			return err
		} else if ok && rows != defaultFunctionRows {
			f.Rows = &rows
		}
		if f.Parallel == "UNSAFE" {
			f.Parallel = ""
		}
		for _, s := range spec.Set {
			f.Set = append(f.Set, FunctionSet{Name: s.Name, Value: s.Value})
		}
		if attr, ok := spec.Attr("comment"); ok {
			c, err := attr.String()
			if err != nil {
				return err
			}
			f.Attrs = append(f.Attrs, &schema.Comment{Text: c})
		}
		s.Objects = append(s.Objects, f)
	}
	return nil
}

func convertMaterializedViews(specs []*materializedView, r *schema.Realm) error {
	bySpec := make(map[*MaterializedView]*materializedView, len(specs))
	for _, spec := range specs {
		name, err := specutil.SchemaName(spec.Schema)
		if err != nil {
			return fmt.Errorf("cannot extract schema name for materialized view %q: %w", spec.Name, err)
		}
		s, ok := r.Schema(name)
		if !ok {
			return fmt.Errorf("schema %q not found for materialized view %q", name, spec.Name)
		}
		if spec.As == cty.NilVal || spec.As.IsNull() || spec.As.Type() != cty.String {
			return fmt.Errorf("materialized view %q missing string as expression", spec.Name)
		}
		m := NewMaterializedView(spec.Name, spec.As.AsString()).SetSchema(s)
		if spec.Unpopulated || spec.AccessMethod != "" || spec.Tablespace != "" || len(spec.StorageParams) > 0 {
			m.Attrs = append(m.Attrs, &MaterializedViewOptions{
				Unpopulated: spec.Unpopulated, AccessMethod: spec.AccessMethod,
				Tablespace: spec.Tablespace, StorageParams: spec.StorageParams,
			})
		}
		t := m.table()
		for _, c := range spec.Columns {
			col, err := convertColumn(c, t)
			if err != nil {
				return err
			}
			t.AddColumns(col)
		}
		for _, idx := range spec.Indexes {
			i, err := convertIndex(idx, t)
			if err != nil {
				return err
			}
			t.AddIndexes(i)
		}
		m.Columns, m.Indexes = t.Columns, t.Indexes
		if attr, ok := spec.Attr("comment"); ok {
			c, err := attr.String()
			if err != nil {
				return err
			}
			m.Attrs = append(m.Attrs, &schema.Comment{Text: c})
		}
		s.AddObjects(m)
		bySpec[m] = spec
	}
	for m, spec := range bySpec {
		if err := convertMaterializedViewDeps(m, spec); err != nil {
			return err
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
		return fmt.Errorf("expect list of references for attribute materialized_view.%s.depends_on: %w", spec.Name, err)
	}
	for i, r := range refs {
		p, err := r.Path()
		if err != nil {
			return fmt.Errorf("extract materialized_view.%s.depends_on references: %w", spec.Name, err)
		}
		if len(p) == 0 {
			return fmt.Errorf("empty reference exists in materialized_view.%s.depends_on[%d]", spec.Name, i)
		}
		q, n, err := specutil.RefName(r, p[0].T)
		if err != nil {
			return fmt.Errorf("extract %s name from materialized_view.%s.depends_on[%d]: %w", p[0].T, spec.Name, i, err)
		}
		s := m.Schema
		if q != "" {
			var ok bool
			if s, ok = m.Schema.Realm.Schema(q); !ok {
				return fmt.Errorf("schema %q not found for materialized_view.%s.depends_on[%d]", q, spec.Name, i)
			}
		}
		switch p[0].T {
		case "table":
			t, ok := s.Table(n)
			if !ok {
				return fmt.Errorf("table %q not found for materialized_view.%s.depends_on[%d]", n, spec.Name, i)
			}
			m.AddDeps(t)
		case "view":
			v, ok := s.View(n)
			if !ok {
				return fmt.Errorf("view %q not found for materialized_view.%s.depends_on[%d]", n, spec.Name, i)
			}
			m.AddDeps(v)
		case "materialized_view":
			v, ok := findMaterializedView(s, n)
			if !ok {
				return fmt.Errorf("materialized view %q not found for materialized_view.%s.depends_on[%d]", n, spec.Name, i)
			}
			m.AddDeps(v)
		case "function":
			o, ok := s.Object(func(o schema.Object) bool {
				f, ok := o.(*Function)
				return ok && f.Name == n
			})
			if !ok {
				return fmt.Errorf("function %q not found for materialized_view.%s.depends_on[%d]", n, spec.Name, i)
			}
			m.AddDeps(o)
		}
	}
	return nil
}

func materializedViewSpec(m *MaterializedView) (*materializedView, error) {
	spec := &materializedView{
		Name:    m.Name,
		As:      cty.StringVal(m.Def),
		Columns: make([]*sqlspec.Column, 0, len(m.Columns)),
		Indexes: make([]*sqlspec.Index, 0, len(m.Indexes)),
	}
	if m.Schema != nil {
		spec.Schema = specutil.SchemaRef(m.Schema.Name)
	}
	if c := (schema.Comment{}); sqlx.Has(m.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
	}
	if o := (MaterializedViewOptions{}); sqlx.Has(m.Attrs, &o) {
		spec.Unpopulated = o.Unpopulated
		spec.AccessMethod = o.AccessMethod
		spec.Tablespace = o.Tablespace
		spec.StorageParams = o.StorageParams
	}
	for _, c := range m.Columns {
		col, err := tableColumnSpec(c, m.table())
		if err != nil {
			return nil, err
		}
		spec.Columns = append(spec.Columns, col)
	}
	for _, idx := range m.Indexes {
		i, err := indexSpec(idx)
		if err != nil {
			return nil, err
		}
		spec.Indexes = append(spec.Indexes, i)
	}
	if attr := materializedViewDeps(m); attr != nil {
		spec.Extra.Attrs = append(spec.Extra.Attrs, attr)
	}
	return spec, nil
}

func materializedViewDeps(m *MaterializedView) *schemahcl.Attr {
	var refs []*schemahcl.Ref
	for _, dep := range m.Deps {
		switch dep := dep.(type) {
		case *schema.Table:
			refs = append(refs, schemahcl.BuildRef([]schemahcl.PathIndex{{T: "table", V: refPath(m.Schema, dep.Schema, dep.Name)}}))
		case *schema.View:
			refs = append(refs, schemahcl.BuildRef([]schemahcl.PathIndex{{T: "view", V: refPath(m.Schema, dep.Schema, dep.Name)}}))
		case *MaterializedView:
			refs = append(refs, schemahcl.BuildRef([]schemahcl.PathIndex{{T: "materialized_view", V: refPath(m.Schema, dep.Schema, dep.Name)}}))
		case *Function:
			refs = append(refs, schemahcl.BuildRef([]schemahcl.PathIndex{{T: "function", V: refPath(m.Schema, dep.Schema, dep.Name)}}))
		}
	}
	if len(refs) == 0 {
		return nil
	}
	return schemahcl.RefsAttr("depends_on", refs...)
}

func refPath(base, s *schema.Schema, name string) []string {
	if base != nil && s != nil && base.Name != s.Name {
		return []string{s.Name, name}
	}
	return []string{name}
}

func functionSpec(f *Function) *function {
	spec := &function{
		Name:            f.Name,
		Args:            f.Args,
		Returns:         f.Returns,
		Language:        f.Lang,
		As:              functionBodyValue(f.Body),
		Volatility:      strings.ToLower(f.Volatility),
		SecurityDefiner: f.SecurityDefiner,
		Strict:          f.Strict,
		Parallel:        strings.ToLower(f.Parallel),
	}
	if f.Cost != nil {
		spec.Cost = cty.NumberFloatVal(*f.Cost)
	}
	if f.Rows != nil {
		spec.Rows = cty.NumberFloatVal(*f.Rows)
	}
	for _, s := range f.Set {
		spec.Set = append(spec.Set, &functionSet{Name: s.Name, Value: s.Value})
	}
	if f.Schema != nil {
		spec.Schema = specutil.SchemaRef(f.Schema.Name)
	}
	if c := (schema.Comment{}); sqlx.Has(f.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
	}
	return spec
}

func sequenceSpec(s *Sequence) (*sqlspec.Sequence, error) {
	spec := &sqlspec.Sequence{Name: s.Name}
	if s.Schema != nil {
		spec.Schema = specutil.SchemaRef(s.Schema.Name)
	}
	if sequenceTypeName(s) != TypeBigInt {
		spec.Type = sequenceTypeName(s)
	}
	if sequenceStart(s) != defaultSeqStart {
		spec.Start = cty.NumberIntVal(s.Start)
	}
	if sequenceIncrement(s) != defaultSeqIncrement {
		spec.Increment = cty.NumberIntVal(s.Increment)
	}
	if s.Min != nil && *s.Min != sequenceMin(&Sequence{Type: s.Type, Increment: s.Increment}) {
		spec.Min = cty.NumberIntVal(*s.Min)
	}
	if s.Max != nil && *s.Max != sequenceMax(&Sequence{Type: s.Type, Increment: s.Increment}) {
		spec.Max = cty.NumberIntVal(*s.Max)
	}
	if sequenceCache(s) != defaultSeqCache {
		spec.Cache = cty.NumberIntVal(s.Cache)
	}
	if s.Cycle {
		spec.Cycle = true
	}
	if c := (schema.Comment{}); sqlx.Has(s.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
	}
	return spec, nil
}

func domainSpec(d *DomainType) (*domain, error) {
	ts, err := columnTypeSpec(d.Type)
	if err != nil {
		return nil, err
	}
	spec := &domain{
		Name:   d.T,
		Type:   ts.Type,
		Null:   sqlx.P(d.Null),
		Checks: make([]*sqlspec.Check, 0, len(d.Checks)),
	}
	if d.Schema != nil {
		spec.Schema = specutil.SchemaRef(d.Schema.Name)
	}
	if d.Default != nil {
		spec.Default = cty.StringVal(exprString(d.Default))
	}
	for _, c := range d.Checks {
		spec.Checks = append(spec.Checks, specutil.FromCheck(c))
	}
	if c := (schema.Comment{}); sqlx.Has(d.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
	}
	if c := (schema.Collation{}); sqlx.Has(d.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("collate", c.V))
	}
	return spec, nil
}

func optionalFloat(v cty.Value) (float64, bool, error) {
	if v == cty.NilVal || v.IsNull() {
		return 0, false, nil
	}
	if v.Type() != cty.Number {
		return 0, false, fmt.Errorf("expected number, got %s", v.Type().FriendlyName())
	}
	f, _ := v.AsBigFloat().Float64()
	return f, true, nil
}

func optionalInt64(v cty.Value) (int64, bool, error) {
	if v == cty.NilVal || v.IsNull() {
		return 0, false, nil
	}
	if v.Type() != cty.Number {
		return 0, false, fmt.Errorf("expected number, got %s", v.Type().FriendlyName())
	}
	i, _ := v.AsBigFloat().Int64()
	return i, true, nil
}

func convertTriggers(specs []*trigger, r *schema.Realm) error {
	for _, spec := range specs {
		t, err := tableByRef(r, spec.On)
		if err != nil {
			return fmt.Errorf("trigger %q: %w", spec.Name, err)
		}
		f, err := functionByRef(r, spec.Execute)
		if err != nil {
			return fmt.Errorf("trigger %q: %w", spec.Name, err)
		}
		tr := &schema.Trigger{
			Name:       spec.Name,
			Table:      t,
			ActionTime: strings.ToUpper(spec.Timing),
			Events:     upperAll(spec.Events),
			ForEach:    strings.ToUpper(spec.Each),
			When:       spec.When,
			Func:       f,
			Args:       spec.Args,
			Deps:       []schema.Object{f},
		}
		if mode, err := triggerEnabledCode(spec.Enabled); err != nil {
			return fmt.Errorf("trigger %q: %w", spec.Name, err)
		} else if mode != "O" {
			tr.Attrs = append(tr.Attrs, &TriggerEnabled{V: mode})
		}
		if attr, ok := spec.Attr("comment"); ok {
			c, err := attr.String()
			if err != nil {
				return err
			}
			tr.Attrs = append(tr.Attrs, &schema.Comment{Text: c})
		}
		t.AddTriggers(tr)
	}
	return nil
}

func triggerSpec(t *schema.Trigger) *trigger {
	spec := &trigger{
		Name:   t.Name,
		On:     specutil.TableSpecRef(t.Table),
		Timing: strings.ToLower(t.ActionTime),
		Events: lowerAll(t.Events),
		Each:   strings.ToLower(t.ForEach),
		Args:   t.Args,
		When:   t.When,
	}
	if f, ok := t.Func.(*Function); ok {
		spec.Execute = specutil.ObjectRef(f.Schema, f)
	}
	if c := (schema.Comment{}); sqlx.Has(t.Attrs, &c) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("comment", c.Text))
	}
	switch triggerEnabled(t.Attrs) {
	case "D":
		spec.Enabled = "disabled"
	case "R":
		spec.Enabled = "replica"
	case "A":
		spec.Enabled = "always"
	}
	return spec
}

func triggerEnabledCode(v string) (string, error) {
	switch strings.ToLower(v) {
	case "", "origin", "enabled":
		return "O", nil
	case "disabled":
		return "D", nil
	case "replica":
		return "R", nil
	case "always":
		return "A", nil
	default:
		return "", fmt.Errorf("invalid enabled mode %q", v)
	}
}

func tableByRef(r *schema.Realm, ref *schemahcl.Ref) (*schema.Table, error) {
	q, n, err := specutil.TableName(ref)
	if err != nil {
		return nil, err
	}
	var matches []*schema.Table
	for _, s := range r.Schemas {
		if q != "" && s.Name != q {
			continue
		}
		if t, ok := s.Table(n); ok {
			matches = append(matches, t)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("referenced table %q not found", n)
	default:
		return nil, fmt.Errorf("multiple tables found for %q", n)
	}
}

func functionByRef(r *schema.Realm, ref *schemahcl.Ref) (*Function, error) {
	q, n, err := specutil.RefName(ref, "function")
	if err != nil {
		return nil, err
	}
	var matches []*Function
	for _, s := range r.Schemas {
		if q != "" && s.Name != q {
			continue
		}
		for _, o := range s.Objects {
			if f, ok := o.(*Function); ok && f.Name == n {
				matches = append(matches, f)
			}
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("referenced function %q not found", n)
	default:
		return nil, fmt.Errorf("multiple functions found for %q", n)
	}
}

func upperAll(v []string) []string {
	r := make([]string, len(v))
	for i := range v {
		r[i] = strings.ToUpper(v[i])
	}
	return r
}

func lowerAll(v []string) []string {
	r := make([]string, len(v))
	for i := range v {
		r[i] = strings.ToLower(v[i])
	}
	return r
}

func functionBodyValue(body string) cty.Value {
	body = sqlspec.MightHeredoc(body)
	if strings.HasPrefix(body, "<<-SQL\n") {
		return schemahcl.RawExprValue(&schemahcl.RawExpr{X: body})
	}
	return cty.StringVal(body)
}

// tableSpec converts from a concrete Postgres sqlspec.Table to a schema.Table.
func tableSpec(t *schema.Table) (*sqlspec.Table, error) {
	spec, err := specutil.FromTable(
		t,
		tableColumnSpec,
		pkSpec,
		indexSpec,
		fromForeignKey,
		fromCheck,
	)
	if err != nil {
		return nil, err
	}
	idxs := make([]*sqlspec.Index, 0, len(spec.Indexes))
	for i, idx1 := range spec.Indexes {
		if len(t.Indexes) <= i || t.Indexes[i].Name != idx1.Name {
			return nil, fmt.Errorf("unexpected spec index %q was not found in table %q", idx1.Name, t.Name)
		}
		if c, ok := uniqueConst(t.Indexes[i].Attrs); ok && c.N != "" {
			spec.Extra.Children = append(spec.Extra.Children, &schemahcl.Resource{
				Type: "unique",
				Name: c.N,
				Attrs: append(
					[]*schemahcl.Attr{schemahcl.RefsAttr("columns", idx1.Columns...)},
					idx1.Extra.Attrs...,
				),
			})
		} else if ex, ok := excludeConst(t.Indexes[i].Attrs); !ok {
			idxs = append(idxs, idx1)
		} else if err := excludeSpec(spec, idx1, t.Indexes[i], ex); err != nil {
			return nil, err
		}
	}
	spec.Indexes = idxs
	if p := (Partition{}); sqlx.Has(t.Attrs, &p) {
		spec.Extra.Children = append(spec.Extra.Children, fromPartition(p))
	}
	tableAttrsSpec(t, spec)
	return spec, nil
}

func fromForeignKey(fk *schema.ForeignKey) (*sqlspec.ForeignKey, error) {
	spec, err := specutil.FromForeignKey(fk)
	if err != nil {
		return nil, err
	}
	if sqlx.Has(fk.Attrs, &NotValid{}) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("not_valid", true))
	}
	return spec, nil
}

func fromCheck(c *schema.Check) *sqlspec.Check {
	spec := specutil.FromCheck(c)
	if sqlx.Has(c.Attrs, &NotValid{}) {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("not_valid", true))
	}
	return spec
}

func pkSpec(idx *schema.Index) (*sqlspec.PrimaryKey, error) {
	spec, err := specutil.FromPrimaryKey(idx)
	if err != nil {
		return nil, err
	}
	spec.Extra.Attrs = indexPKSpec(idx, spec.Extra.Attrs)
	return spec, nil
}

func indexSpec(idx *schema.Index) (*sqlspec.Index, error) {
	spec, err := specutil.FromIndex(idx, partAttr)
	if err != nil {
		return nil, err
	}
	// Avoid printing the index type if it is the default.
	if i := (IndexType{}); sqlx.Has(idx.Attrs, &i) && strings.ToUpper(i.T) != IndexTypeBTree {
		var attr *schemahcl.Attr
		switch strings.ToUpper(i.T) {
		case IndexTypeBRIN, IndexTypeHash, IndexTypeGIN, IndexTypeGiST, IndexTypeSPGiST:
			attr = specutil.VarAttr("type", strings.ToUpper(i.T))
		default:
			attr = schemahcl.StringAttr("type", i.T)
		}
		spec.Extra.Attrs = append(spec.Extra.Attrs, attr)
	}
	if i := (IndexPredicate{}); sqlx.Has(idx.Attrs, &i) && i.P != "" {
		spec.Extra.Attrs = append(spec.Extra.Attrs, specutil.VarAttr("where", strconv.Quote(i.P)))
	}
	if i := (IndexNullsDistinct{}); sqlx.Has(idx.Attrs, &i) && !i.V {
		spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("nulls_distinct", i.V))
	}
	spec.Extra.Attrs = indexPKSpec(idx, spec.Extra.Attrs)
	return spec, nil
}

func indexPKSpec(idx *schema.Index, attrs []*schemahcl.Attr) []*schemahcl.Attr {
	if i := (IndexInclude{}); sqlx.Has(idx.Attrs, &i) && len(i.Columns) > 0 {
		refs := make([]*schemahcl.Ref, 0, len(i.Columns))
		for _, c := range i.Columns {
			refs = append(refs, specutil.ColumnRef(c.Name))
		}
		attrs = append(attrs, schemahcl.RefsAttr("include", refs...))
	}
	if p, ok := indexStorageParams(idx.Attrs); ok {
		if p.PagesPerRange != 0 && p.PagesPerRange != defaultPagesPerRange {
			attrs = append(attrs, schemahcl.Int64Attr("page_per_range", p.PagesPerRange))
		}
		if p.AutoSummarize {
			attrs = append(attrs, schemahcl.BoolAttr("auto_summarize", true))
		}
	}
	return attrs
}

func partAttr(idx *schema.Index, part *schema.IndexPart, spec *sqlspec.IndexPart) error {
	if op := (IndexOpClass{}); sqlx.Has(part.Attrs, &op) {
		switch d, err := op.DefaultFor(idx, part); {
		case err != nil:
			return err
		case d:
		case len(op.Params) > 0:
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.RawAttr("ops", op.String()))
		case postgresop.HasClass(op.String()):
			spec.Extra.Attrs = append(spec.Extra.Attrs, specutil.VarAttr("ops", op.String()))
		default:
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.StringAttr("ops", op.String()))
		}
	}
	if nulls := (IndexColumnProperty{}); sqlx.Has(part.Attrs, &nulls) {
		switch {
		case part.Desc && nulls.NullsLast:
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("nulls_last", true))
		case !part.Desc && nulls.NullsFirst:
			spec.Extra.Attrs = append(spec.Extra.Attrs, schemahcl.BoolAttr("nulls_first", true))
		}
	}
	return nil
}

// tableColumnSpec converts from a concrete Postgres schema.Column into a sqlspec.Column.
func tableColumnSpec(c *schema.Column, _ *schema.Table) (*sqlspec.Column, error) {
	s, err := specutil.FromColumn(c, columnTypeSpec)
	if err != nil {
		return nil, err
	}
	if i := (&Identity{}); sqlx.Has(c.Attrs, i) {
		s.Extra.Children = append(s.Extra.Children, fromIdentity(i))
	}
	if x := (schema.GeneratedExpr{}); sqlx.Has(c.Attrs, &x) {
		s.Extra.Children = append(s.Extra.Children, specutil.FromGenExpr(x, generatedType))
	}
	return s, nil
}

// fromIdentity returns the resource spec for representing the identity attributes.
func fromIdentity(i *Identity) *schemahcl.Resource {
	id := &schemahcl.Resource{
		Type: "identity",
		Attrs: []*schemahcl.Attr{
			specutil.VarAttr("generated", strings.ToUpper(specutil.Var(i.Generation))),
		},
	}
	if s := i.Sequence; s != nil {
		if s.Start != 1 {
			id.Attrs = append(id.Attrs, schemahcl.Int64Attr("start", s.Start))
		}
		if s.Increment != 1 {
			id.Attrs = append(id.Attrs, schemahcl.Int64Attr("increment", s.Increment))
		}
	}
	return id
}

// columnTypeSpec converts from a concrete Postgres schema.Type into sqlspec.Column Type.
func columnTypeSpec(t schema.Type) (*sqlspec.Column, error) {
	switch o := t.(type) {
	case *schema.EnumType:
		return &sqlspec.Column{
			Type: &schemahcl.Type{
				IsRef: true,
				T:     specutil.ObjectRef(o.Schema, o).V},
		}, nil
	case *CompositeType:
		return &sqlspec.Column{
			Type: &schemahcl.Type{
				IsRef: true,
				T:     specutil.ObjectRef(o.Schema, o).V},
		}, nil
	case *DomainType:
		return &sqlspec.Column{
			Type: &schemahcl.Type{
				IsRef: true,
				T:     specutil.ObjectRef(o.Schema, o).V},
		}, nil
	default:
		st, err := TypeRegistry.Convert(t)
		if err != nil {
			return nil, err
		}
		return &sqlspec.Column{Type: st}, nil
	}
}

// TypeRegistry contains the supported TypeSpecs for the Postgres driver.
var TypeRegistry = schemahcl.NewRegistry(
	schemahcl.WithSpecFunc(typeSpec),
	schemahcl.WithParser(ParseType),
	schemahcl.WithSpecs(
		schemahcl.NewTypeSpec(TypeBit, schemahcl.WithAttributes(&schemahcl.TypeAttr{Name: "len", Kind: reflect.Int64})),
		schemahcl.AliasTypeSpec("bit_varying", TypeBitVar, schemahcl.WithAttributes(&schemahcl.TypeAttr{Name: "len", Kind: reflect.Int64})),
		schemahcl.NewTypeSpec(TypeVarChar, schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.AliasTypeSpec("character_varying", TypeCharVar, schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.NewTypeSpec(TypeChar, schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.NewTypeSpec(TypeCharacter, schemahcl.WithAttributes(schemahcl.SizeTypeAttr(false))),
		schemahcl.NewTypeSpec(TypeBPChar),
		schemahcl.NewTypeSpec(TypeInt2),
		schemahcl.NewTypeSpec(TypeInt4),
		schemahcl.NewTypeSpec(TypeInt8),
		schemahcl.NewTypeSpec(TypeInt),
		schemahcl.NewTypeSpec(TypeInteger),
		schemahcl.NewTypeSpec(TypeSmallInt),
		schemahcl.NewTypeSpec(TypeBigInt),
		schemahcl.NewTypeSpec(TypeText),
		schemahcl.NewTypeSpec(TypeBoolean),
		schemahcl.NewTypeSpec(TypeBool),
		schemahcl.NewTypeSpec(TypeBytea),
		schemahcl.NewTypeSpec(TypeCIDR),
		schemahcl.NewTypeSpec(TypeInet),
		schemahcl.NewTypeSpec(TypeMACAddr),
		schemahcl.NewTypeSpec(TypeMACAddr8),
		schemahcl.NewTypeSpec(TypeCircle),
		schemahcl.NewTypeSpec(TypeLine),
		schemahcl.NewTypeSpec(TypeLseg),
		schemahcl.NewTypeSpec(TypeBox),
		schemahcl.NewTypeSpec(TypePath),
		schemahcl.NewTypeSpec(TypePoint),
		schemahcl.NewTypeSpec(TypePolygon),
		schemahcl.NewTypeSpec(TypeDate),
		schemahcl.NewTypeSpec(TypeTime, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr()), formatTime()),
		schemahcl.NewTypeSpec(TypeTimeTZ, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr()), formatTime()),
		schemahcl.NewTypeSpec(TypeTimestampTZ, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr()), formatTime()),
		schemahcl.NewTypeSpec(TypeTimestamp, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr()), formatTime()),
		schemahcl.AliasTypeSpec("double_precision", TypeDouble),
		schemahcl.NewTypeSpec(TypeReal),
		schemahcl.NewTypeSpec(TypeFloat, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr())),
		schemahcl.NewTypeSpec(TypeFloat8),
		schemahcl.NewTypeSpec(TypeFloat4),
		schemahcl.NewTypeSpec(TypeNumeric, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr(), schemahcl.ScaleTypeAttr())),
		schemahcl.NewTypeSpec(TypeDecimal, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr(), schemahcl.ScaleTypeAttr())),
		schemahcl.NewTypeSpec(TypeSmallSerial),
		schemahcl.NewTypeSpec(TypeSerial),
		schemahcl.NewTypeSpec(TypeBigSerial),
		schemahcl.NewTypeSpec(TypeSerial2),
		schemahcl.NewTypeSpec(TypeSerial4),
		schemahcl.NewTypeSpec(TypeSerial8),
		schemahcl.NewTypeSpec(TypeXML),
		schemahcl.NewTypeSpec(TypeJSON),
		schemahcl.NewTypeSpec(TypeJSONB),
		schemahcl.NewTypeSpec(TypeUUID),
		schemahcl.NewTypeSpec(TypeMoney),
		schemahcl.NewTypeSpec(TypeTSVector),
		schemahcl.NewTypeSpec(TypeTSQuery),
		schemahcl.NewTypeSpec(TypeInt4Range),
		schemahcl.NewTypeSpec(TypeInt4MultiRange),
		schemahcl.NewTypeSpec(TypeInt8Range),
		schemahcl.NewTypeSpec(TypeInt8MultiRange),
		schemahcl.NewTypeSpec(TypeNumRange),
		schemahcl.NewTypeSpec(TypeNumMultiRange),
		schemahcl.NewTypeSpec(TypeTSRange),
		schemahcl.NewTypeSpec(TypeTSMultiRange),
		schemahcl.NewTypeSpec(TypeTSTZRange),
		schemahcl.NewTypeSpec(TypeTSTZMultiRange),
		schemahcl.NewTypeSpec(TypeDateRange),
		schemahcl.NewTypeSpec(TypeDateMultiRange),
		schemahcl.NewTypeSpec("hstore"),
		schemahcl.NewTypeSpec(TypeXID),
		schemahcl.NewTypeSpec(TypeXID8),
	),
	// PostgreSQL internal, pseudo, and special types.
	schemahcl.WithSpecs(func() (specs []*schemahcl.TypeSpec) {
		for _, t := range []string{
			typeOID, typeRegClass, typeRegCollation, typeRegConfig, typeRegDictionary, typeRegNamespace,
			typeName, typeRegOper, typeRegOperator, typeRegProc, typeRegProcedure, typeRegRole, typeRegType,
			typeAny, typeAnyElement, typeAnyArray, typeAnyNonArray, typeAnyEnum, typeInternal, typeRecord,
			typeTrigger, typeEventTrigger, typeVoid, typeUnknown,
		} {
			specs = append(specs, schemahcl.NewTypeSpec(t))
		}
		return specs
	}()...),
	schemahcl.WithSpecs(func() (specs []*schemahcl.TypeSpec) {
		opts := []schemahcl.TypeSpecOption{
			schemahcl.WithToSpec(func(t schema.Type) (*schemahcl.Type, error) {
				i, ok := t.(*IntervalType)
				if !ok {
					return nil, fmt.Errorf("postgres: unexpected interval type %T", t)
				}
				spec := &schemahcl.Type{T: TypeInterval}
				if i.F != "" {
					spec.T = specutil.Var(strings.ToLower(i.F))
				}
				if p := i.Precision; p != nil && *p != defaultTimePrecision {
					spec.Attrs = []*schemahcl.Attr{schemahcl.IntAttr("precision", *p)}
				}
				return spec, nil
			}),
			schemahcl.WithFromSpec(func(t *schemahcl.Type) (schema.Type, error) {
				i := &IntervalType{T: TypeInterval}
				if t.T != TypeInterval {
					i.F = specutil.FromVar(t.T)
				}
				if a, ok := attr(t, "precision"); ok {
					p, err := a.Int()
					if err != nil {
						return nil, fmt.Errorf(`postgres: parsing attribute "precision": %w`, err)
					}
					if p != defaultTimePrecision {
						i.Precision = &p
					}
				}
				return i, nil
			}),
		}
		for _, f := range []string{"interval", "second", "day to second", "hour to second", "minute to second"} {
			specs = append(specs, schemahcl.NewTypeSpec(specutil.Var(f), append(opts, schemahcl.WithAttributes(schemahcl.PrecisionTypeAttr()))...))
		}
		for _, f := range []string{"year", "month", "day", "hour", "minute", "year to month", "day to hour", "day to minute", "hour to minute"} {
			specs = append(specs, schemahcl.NewTypeSpec(specutil.Var(f), opts...))
		}
		return specs
	}()...),
)

func attr(typ *schemahcl.Type, key string) (*schemahcl.Attr, bool) {
	for _, a := range typ.Attrs {
		if a.K == key {
			return a, true
		}
	}
	return nil, false
}

func typeSpec(t schema.Type) (*schemahcl.Type, error) {
	if t, ok := t.(*schema.TimeType); ok && t.T != TypeDate {
		spec := &schemahcl.Type{T: timeAlias(t.T)}
		if p := t.Precision; p != nil && *p != defaultTimePrecision {
			spec.Attrs = []*schemahcl.Attr{schemahcl.IntAttr("precision", *p)}
		}
		return spec, nil
	}
	s, err := FormatType(t)
	if err != nil {
		return nil, err
	}
	return &schemahcl.Type{T: s}, nil
}

// formatTime overrides the default printing logic done by schemahcl.hclType.
func formatTime() schemahcl.TypeSpecOption {
	return schemahcl.WithTypeFormatter(func(t *schemahcl.Type) (string, error) {
		a, ok := attr(t, "precision")
		if !ok {
			return t.T, nil
		}
		p, err := a.Int()
		if err != nil {
			return "", fmt.Errorf(`postgres: parsing attribute "precision": %w`, err)
		}
		return FormatType(&schema.TimeType{T: t.T, Precision: &p})
	})
}

// generatedType normalizes the generated-column kind. STORED remains the default
// for backwards compatibility; PostgreSQL added VIRTUAL columns in version 18.
func generatedType(t string) string {
	if t == "" {
		return "STORED"
	}
	return strings.ToUpper(t)
}
