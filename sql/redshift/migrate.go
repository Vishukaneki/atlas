// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package redshift

import (
	"context"
	"fmt"
	"strings"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
)

// DefaultPlan plans Redshift changes without a live connection.
var DefaultPlan migrate.PlanApplier = &planApply{conn: &conn{ExecQuerier: sqlx.NoRows}}

type planApply struct{ *conn }

func (p *planApply) PlanChanges(_ context.Context, name string, changes []schema.Change, opts ...migrate.PlanOption) (*migrate.Plan, error) {
	s := &state{conn: p.conn, Plan: migrate.Plan{Name: name, Transactional: true}}
	for _, opt := range opts {
		opt(&s.PlanOptions)
	}
	var err error
	changes, err = expandViewReplacements(changes)
	if err != nil {
		return nil, err
	}
	changes, err = expandMaterializedViewReplacements(changes)
	if err != nil {
		return nil, err
	}
	if s.PlanOptions.Mode != migrate.PlanModeUnsortedDump {
		changes, err = sqlx.DetachCycles(changes)
		if err != nil {
			return nil, err
		}
		changes = sqlx.SortChanges(changes, &sqlx.SortOptions{})
	}
	for _, change := range changes {
		if err := s.plan(change); err != nil {
			return nil, err
		}
	}
	if err := sqlx.SetReversible(&s.Plan); err != nil {
		return nil, err
	}
	return &s.Plan, nil
}

func (p *planApply) ApplyChanges(ctx context.Context, changes []schema.Change, opts ...migrate.PlanOption) error {
	return sqlx.ApplyChanges(ctx, changes, p, opts...)
}

type state struct {
	*conn
	migrate.Plan
	migrate.PlanOptions
}

type viewReplacement struct {
	from, to *schema.View
}

type objectReplacement struct {
	from, to schema.Object
}

func (s *state) plan(change schema.Change) error {
	switch c := change.(type) {
	case *schema.AddSchema:
		b := s.Build("CREATE SCHEMA")
		if sqlx.Has(c.Extra, &schema.IfNotExists{}) {
			b.P("IF NOT EXISTS")
		}
		b.Ident(c.S.Name)
		s.append(&migrate.Change{Cmd: b.String(), Reverse: s.Build("DROP SCHEMA").Ident(c.S.Name).String(), Source: c})
		return s.comment("SCHEMA", s.Build("").Ident(c.S.Name).String(), c.S.Attrs, "")
	case *schema.DropSchema:
		b := s.Build("DROP SCHEMA").Ident(c.S.Name).P("CASCADE")
		s.append(&migrate.Change{Cmd: b.String(), Source: c})
	case *schema.ModifySchema:
		for _, change := range c.Changes {
			if err := s.commentChange("SCHEMA", s.Build("").Ident(c.S.Name).String(), change, c); err != nil {
				return err
			}
		}
	case *schema.AddTable:
		return s.addTable(c)
	case *schema.DropTable:
		b := s.Build("DROP TABLE")
		if sqlx.Has(c.Extra, &schema.IfExists{}) {
			b.P("IF EXISTS")
		}
		b.Table(c.T)
		s.append(&migrate.Change{Cmd: b.String(), Source: c})
	case *schema.RenameTable:
		cmd := s.Build("ALTER TABLE").Table(c.From).P("RENAME TO").Ident(c.To.Name).String()
		rev := s.Build("ALTER TABLE").Table(c.To).P("RENAME TO").Ident(c.From.Name).String()
		s.append(&migrate.Change{Cmd: cmd, Reverse: rev, Source: c})
	case *schema.ModifyTable:
		return s.modifyTable(c)
	case *schema.AddView:
		return s.addView(c)
	case *schema.DropView:
		return s.dropView(c)
	case *schema.ModifyView:
		return s.modifyView(c)
	case *schema.RenameView:
		return s.renameView(c)
	case *schema.AddObject:
		m, ok := c.O.(*MaterializedView)
		if !ok {
			return fmt.Errorf("redshift: unsupported object %T", c.O)
		}
		return s.addMaterializedView(c, m)
	case *schema.DropObject:
		m, ok := c.O.(*MaterializedView)
		if !ok {
			return fmt.Errorf("redshift: unsupported object %T", c.O)
		}
		return s.dropMaterializedView(c, m)
	case *schema.ModifyObject:
		from, fok := c.From.(*MaterializedView)
		to, tok := c.To.(*MaterializedView)
		if !fok || !tok {
			return fmt.Errorf("redshift: unsupported object change %T -> %T", c.From, c.To)
		}
		return s.modifyMaterializedView(c, from, to)
	default:
		return fmt.Errorf("redshift: unsupported change %T", change)
	}
	return nil
}

func (s *state) addTable(add *schema.AddTable) error {
	t := add.T
	if len(t.Columns) == 0 {
		return fmt.Errorf("redshift: table %q must define at least one column", t.Name)
	}
	for _, idx := range t.Indexes {
		if err := validateUnique(t, idx); err != nil {
			return err
		}
	}
	if hasChecks(t) {
		return fmt.Errorf("redshift: CHECK constraints are not supported")
	}
	if err := validateTableAttrs(t); err != nil {
		return err
	}
	b := s.Build("CREATE TABLE")
	if sqlx.Has(add.Extra, &schema.IfNotExists{}) {
		b.P("IF NOT EXISTS")
	}
	b.Table(t)
	if err := b.WrapIndentErr(func(b *sqlx.Builder) error {
		for j, c := range t.Columns {
			if j > 0 {
				b.Comma()
			}
			b.NL()
			if err := s.column(b, c); err != nil {
				return err
			}
		}
		if t.PrimaryKey != nil {
			b.Comma().NL()
			constraintName(b, t.PrimaryKey.Name)
			b.P("PRIMARY KEY")
			indexParts(b, t.PrimaryKey.Parts)
		}
		for _, idx := range t.Indexes {
			b.Comma().NL()
			constraintName(b, idx.Name)
			b.P("UNIQUE")
			indexParts(b, idx.Parts)
		}
		for _, fk := range t.ForeignKeys {
			b.Comma().NL()
			if err := s.foreignKey(b, fk); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if d := distStyle(t); d != "AUTO" {
		b.P("DISTSTYLE", d)
	}
	if k := sortKey(t); strings.ToUpper(k.Type) != "AUTO" {
		b.P(strings.ToUpper(k.Type), "SORTKEY")
		b.Wrap(func(b *sqlx.Builder) {
			for j, c := range k.Columns {
				if j > 0 {
					b.Comma()
				}
				b.Ident(c.Name)
			}
		})
	}
	drop := s.Build("DROP TABLE").Table(t).String()
	s.append(&migrate.Change{Cmd: b.String(), Reverse: drop, Source: add})
	if err := s.comment("TABLE", s.Build("").Table(t).String(), t.Attrs, ""); err != nil {
		return err
	}
	for _, c := range t.Columns {
		if err := s.comment("COLUMN", s.Build("").TableColumn(t, c).String(), c.Attrs, ""); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) modifyTable(mod *schema.ModifyTable) error {
	if err := validateTableAttrs(mod.T); err != nil {
		return err
	}
	for _, change := range mod.Changes {
		switch c := change.(type) {
		case *schema.AddColumn:
			if _, ok := identity(c.C.Attrs); ok {
				return fmt.Errorf("redshift: identity columns cannot be added with ALTER TABLE ADD COLUMN")
			}
			if hasDistKey(c.C.Attrs) {
				return fmt.Errorf("redshift: adding a DISTKEY column requires altering the table distribution")
			}
			b := s.Build("ALTER TABLE").Table(mod.T).P("ADD COLUMN")
			if err := s.column(b, c.C); err != nil {
				return err
			}
			s.append(&migrate.Change{Cmd: b.String(), Reverse: s.Build("ALTER TABLE").Table(mod.T).P("DROP COLUMN").Ident(c.C.Name).String(), Source: mod})
			if err := s.comment("COLUMN", s.Build("").TableColumn(mod.T, c.C).String(), c.C.Attrs, ""); err != nil {
				return err
			}
		case *schema.DropColumn:
			s.append(&migrate.Change{Cmd: s.Build("ALTER TABLE").Table(mod.T).P("DROP COLUMN").Ident(c.C.Name).String(), Source: mod})
		case *schema.RenameColumn:
			cmd := s.Build("ALTER TABLE").Table(mod.T).P("RENAME COLUMN").Ident(c.From.Name).P("TO").Ident(c.To.Name).String()
			rev := s.Build("ALTER TABLE").Table(mod.T).P("RENAME COLUMN").Ident(c.To.Name).P("TO").Ident(c.From.Name).String()
			s.append(&migrate.Change{Cmd: cmd, Reverse: rev, Source: mod})
		case *schema.ModifyColumn:
			change := c.Change
			if change.Is(schema.ChangeComment) {
				var from, to schema.Comment
				sqlx.Has(c.From.Attrs, &from)
				sqlx.Has(c.To.Attrs, &to)
				cmd := s.Build("COMMENT ON COLUMN").TableColumn(mod.T, c.To).P("IS", nullableQuote(to.Text)).String()
				rev := s.Build("COMMENT ON COLUMN").TableColumn(mod.T, c.From).P("IS", nullableQuote(from.Text)).String()
				s.append(&migrate.Change{Cmd: cmd, Reverse: rev, Source: mod})
				change &^= schema.ChangeComment
			}
			if change == schema.NoChange {
				continue
			}
			if change == schema.ChangeAttr && !identityChanged(c.From.Attrs, c.To.Attrs) && encodingAttrChanged(c.From.Attrs, c.To.Attrs) {
				if err := s.alterEncoding(mod, c); err != nil {
					return err
				}
				continue
			}
			if change == schema.ChangeType {
				if err := s.alterVarchar(mod, c); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("redshift: modifying column %q is not supported yet", c.To.Name)
		case *schema.AddPrimaryKey:
			if err := validatePrimaryKey(mod.T, c.P); err != nil {
				return err
			}
			b := s.Build("ALTER TABLE").Table(mod.T).P("ADD")
			constraintName(b, c.P.Name)
			b.P("PRIMARY KEY")
			indexParts(b, c.P.Parts)
			s.append(&migrate.Change{Cmd: b.String(), Source: mod})
		case *schema.DropPrimaryKey:
			if c.P.Name == "" {
				return fmt.Errorf("redshift: dropping a primary key requires its constraint name")
			}
			s.dropConstraint(mod, c.P.Name)
		case *schema.AddForeignKey:
			b := s.Build("ALTER TABLE").Table(mod.T).P("ADD")
			if err := s.foreignKey(b, c.F); err != nil {
				return err
			}
			s.append(&migrate.Change{Cmd: b.String(), Source: mod})
		case *schema.DropForeignKey:
			if c.F.Symbol == "" {
				return fmt.Errorf("redshift: dropping a foreign key requires its constraint name")
			}
			s.dropConstraint(mod, c.F.Symbol)
		case *schema.AddIndex:
			if err := validateUnique(mod.T, c.I); err != nil {
				return err
			}
			b := s.Build("ALTER TABLE").Table(mod.T).P("ADD")
			constraintName(b, c.I.Name)
			b.P("UNIQUE")
			indexParts(b, c.I.Parts)
			s.append(&migrate.Change{Cmd: b.String(), Source: mod})
		case *schema.DropIndex:
			if err := validateUnique(mod.T, c.I); err != nil {
				return err
			}
			if c.I.Name == "" {
				return fmt.Errorf("redshift: dropping a unique constraint requires its name")
			}
			s.dropConstraint(mod, c.I.Name)
		case *schema.ModifyIndex, *schema.RenameIndex:
			return fmt.Errorf("redshift: modifying unique constraints is not supported yet")
		case *schema.AddAttr:
			if _, ok := c.A.(*schema.Comment); !ok {
				return fmt.Errorf("redshift: altering table physical attribute %T is not supported yet", c.A)
			}
			if err := s.commentChange("TABLE", s.Build("").Table(mod.T).String(), c, mod); err != nil {
				return err
			}
		case *schema.DropAttr:
			if _, ok := c.A.(*schema.Comment); !ok {
				return fmt.Errorf("redshift: altering table physical attribute %T is not supported yet", c.A)
			}
			if err := s.commentChange("TABLE", s.Build("").Table(mod.T).String(), c, mod); err != nil {
				return err
			}
		case *schema.ModifyAttr:
			switch from := c.From.(type) {
			case *schema.Comment:
				if _, ok := c.To.(*schema.Comment); !ok {
					return fmt.Errorf("redshift: mismatched table attributes %T and %T", c.From, c.To)
				}
				if err := s.commentChange("TABLE", s.Build("").Table(mod.T).String(), c, mod); err != nil {
					return err
				}
			case *distribution:
				to, ok := c.To.(*distribution)
				if !ok {
					return fmt.Errorf("redshift: mismatched table attributes %T and %T", c.From, c.To)
				}
				if err := s.alterDistribution(mod, from, to, c); err != nil {
					return err
				}
			case *SortKey:
				to, ok := c.To.(*SortKey)
				if !ok {
					return fmt.Errorf("redshift: mismatched table attributes %T and %T", c.From, c.To)
				}
				if err := s.alterSortKey(mod, from, to, c); err != nil {
					return err
				}
			default:
				return fmt.Errorf("redshift: altering table physical attribute %T is not supported yet", c.From)
			}
		default:
			return fmt.Errorf("redshift: unsupported table change %T", change)
		}
	}
	return nil
}

func (s *state) addView(add *schema.AddView) error {
	if err := validateViewAttrs(add.V); err != nil {
		return err
	}
	create := s.createView("CREATE VIEW", add.V)
	drop := s.Build("DROP VIEW").Table(viewTable(add.V)).String()
	s.append(&migrate.Change{Cmd: create, Reverse: drop, Source: add})
	return s.comment("VIEW", s.Build("").Table(viewTable(add.V)).String(), add.V.Attrs, "")
}

func (s *state) dropView(drop *schema.DropView) error {
	if err := validateViewAttrs(drop.V); err != nil {
		return err
	}
	b := s.Build("DROP VIEW")
	if sqlx.Has(drop.Extra, &schema.IfExists{}) {
		b.P("IF EXISTS")
	}
	b.Table(viewTable(drop.V))
	reverse := any(s.createView("CREATE VIEW", drop.V))
	var comment schema.Comment
	if sqlx.Has(drop.V.Attrs, &comment) {
		reverse = []string{
			reverse.(string),
			s.Build("COMMENT ON VIEW").Table(viewTable(drop.V)).P("IS", quote(comment.Text)).String(),
		}
	}
	s.append(&migrate.Change{Cmd: b.String(), Reverse: reverse, Source: drop})
	return nil
}

func (s *state) modifyView(mod *schema.ModifyView) error {
	if err := validateViewAttrs(mod.From); err != nil {
		return err
	}
	if err := validateViewAttrs(mod.To); err != nil {
		return err
	}
	if sqlx.BodyDefChanged(mod.From.Def, mod.To.Def) {
		s.append(&migrate.Change{
			Cmd:     s.createView("CREATE OR REPLACE VIEW", mod.To),
			Reverse: s.createView("CREATE OR REPLACE VIEW", mod.From),
			Source:  mod,
		})
	}
	if change := sqlx.CommentDiff(mod.From.Attrs, mod.To.Attrs); change != nil {
		return s.commentChange("VIEW", s.Build("").Table(viewTable(mod.To)).String(), change, mod)
	}
	return nil
}

func (s *state) renameView(rename *schema.RenameView) error {
	if rename.From.Schema == nil || rename.To.Schema == nil {
		return fmt.Errorf("redshift: renamed view has no schema")
	}
	cmd := s.Build("ALTER VIEW").Table(viewTable(rename.From)).P("RENAME TO").Ident(rename.To.Name).String()
	reverse := s.Build("ALTER VIEW").Table(viewTable(rename.To)).P("RENAME TO").Ident(rename.From.Name).String()
	s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: rename})
	return nil
}

func (s *state) createView(command string, v *schema.View) string {
	b := s.Build(command).Table(viewTable(v))
	if len(v.Columns) > 0 {
		b.Wrap(func(b *sqlx.Builder) {
			for i, c := range v.Columns {
				if i > 0 {
					b.Comma()
				}
				b.Ident(c.Name)
			}
		})
	}
	b.P("AS").P(sqlx.TrimViewExtra(v.Def))
	if hasNoSchemaBinding(v.Attrs) {
		b.P("WITH NO SCHEMA BINDING")
	}
	return b.String()
}

func viewTable(v *schema.View) *schema.Table {
	return &schema.Table{Name: v.Name, Schema: v.Schema}
}

// expandViewReplacements exposes destructive view lifecycles to the generic
// dependency sorter. Hiding DROP/CREATE inside ModifyView would let dependent
// standard views be ordered incorrectly.
func expandViewReplacements(changes []schema.Change) ([]schema.Change, error) {
	var replacements []viewReplacement
	for _, change := range changes {
		mod, ok := change.(*schema.ModifyView)
		if !ok {
			continue
		}
		replaceable, err := viewModificationReplaceable(mod)
		if err != nil {
			return nil, err
		}
		if !replaceable {
			replacements = append(replacements, viewReplacement{from: mod.From, to: mod.To})
		}
	}
	// An unchanged standard view still blocks DROP of a view it references.
	// Recreate the full dependent closure so Redshift's default RESTRICT
	// behavior and Atlas's dependency sorter agree.
	for i := 0; i < len(replacements); i++ {
		root := replacements[i]
		if root.from.Schema == nil || root.to.Schema == nil {
			continue
		}
		for _, dependent := range root.from.Schema.Views {
			if !viewDependsOn(dependent, root.from) {
				continue
			}
			target, ok := root.to.Schema.View(dependent.Name)
			if !ok || replacementIndex(replacements, dependent) != -1 {
				continue
			}
			replacements = append(replacements, viewReplacement{from: dependent, to: target})
		}
	}

	expanded := make([]schema.Change, 0, len(changes)+2*len(replacements))
	for _, change := range changes {
		if v := changedView(change); v != nil && replacementIndex(replacements, v) != -1 {
			continue
		}
		expanded = append(expanded, change)
	}
	for i := len(replacements) - 1; i >= 0; i-- {
		expanded = append(expanded, &schema.DropView{V: replacements[i].from})
	}
	for _, replacement := range replacements {
		expanded = append(expanded, &schema.AddView{V: replacement.to})
	}
	return expanded, nil
}

func viewModificationReplaceable(mod *schema.ModifyView) (bool, error) {
	if !sqlx.BodyDefChanged(mod.From.Def, mod.To.Def) &&
		hasNoSchemaBinding(mod.From.Attrs) == hasNoSchemaBinding(mod.To.Attrs) {
		return true, nil
	}
	if hasNoSchemaBinding(mod.From.Attrs) != hasNoSchemaBinding(mod.To.Attrs) {
		return false, nil
	}
	return viewColumnsReplaceable(mod.From, mod.To)
}

func replacementIndex(replacements []viewReplacement, v *schema.View) int {
	for i := range replacements {
		if sameViewObject(replacements[i].from, v) {
			return i
		}
	}
	return -1
}

func changedView(change schema.Change) *schema.View {
	switch change := change.(type) {
	case *schema.AddView:
		return change.V
	case *schema.DropView:
		return change.V
	case *schema.ModifyView:
		return change.From
	default:
		return nil
	}
}

func viewDependsOn(v, dependency *schema.View) bool {
	for _, object := range v.Deps {
		if referenced, ok := object.(*schema.View); ok && sameViewObject(referenced, dependency) {
			return true
		}
	}
	return false
}

func sameViewObject(a, b *schema.View) bool {
	return a != nil && b != nil && a.Name == b.Name && a.Schema != nil && b.Schema != nil && a.Schema.Name == b.Schema.Name
}

func viewColumnsReplaceable(from, to *schema.View) (bool, error) {
	// Redshift is stricter than PostgreSQL: OR REPLACE requires the exact same
	// number of columns, in the same order, with the same names and types.
	if len(from.Columns) == 0 || len(from.Columns) != len(to.Columns) {
		return false, nil
	}
	for i := range from.Columns {
		if from.Columns[i].Name != to.Columns[i].Name {
			return false, nil
		}
		ft, err := FormatType(from.Columns[i].Type.Type)
		if err != nil {
			return false, err
		}
		tt, err := FormatType(to.Columns[i].Type.Type)
		if err != nil {
			return false, err
		}
		if ft != tt {
			return false, nil
		}
	}
	return true, nil
}

func expandMaterializedViewReplacements(changes []schema.Change) ([]schema.Change, error) {
	var replacements []objectReplacement
	for _, change := range changes {
		modify, ok := change.(*schema.ModifyObject)
		if !ok {
			continue
		}
		from, fok := modify.From.(*MaterializedView)
		to, tok := modify.To.(*MaterializedView)
		if !fok || !tok {
			continue
		}
		if sqlx.BodyDefChanged(from.Def, to.Def) {
			replacements = append(replacements, objectReplacement{from: from, to: to})
		}
	}
	for i := 0; i < len(replacements); i++ {
		root := replacements[i]
		current, target := objectSchema(root.from), objectSchema(root.to)
		if current == nil || target == nil {
			continue
		}
		for _, dependent := range materializedDependents(current, root.from) {
			to, ok := matchingSchemaObject(target, dependent)
			if !ok || objectReplacementIndex(replacements, dependent) != -1 {
				continue
			}
			replacements = append(replacements, objectReplacement{from: dependent, to: to})
		}
	}
	if len(replacements) == 0 {
		return changes, nil
	}
	expanded := make([]schema.Change, 0, len(changes)+2*len(replacements))
	for _, change := range changes {
		if object := changedSchemaObject(change); object != nil && objectReplacementIndex(replacements, object) != -1 {
			continue
		}
		expanded = append(expanded, change)
	}
	// Dependents are discovered breadth-first, so reverse order is the safe
	// drop order and forward order is the safe create order even in dump mode.
	for i := len(replacements) - 1; i >= 0; i-- {
		switch object := replacements[i].from.(type) {
		case *schema.View:
			expanded = append(expanded, &schema.DropView{V: object})
		case *MaterializedView:
			expanded = append(expanded, &schema.DropObject{O: object})
		}
	}
	for _, replacement := range replacements {
		switch object := replacement.to.(type) {
		case *schema.View:
			expanded = append(expanded, &schema.AddView{V: object})
		case *MaterializedView:
			expanded = append(expanded, &schema.AddObject{O: object})
		}
	}
	return expanded, nil
}

func materializedDependents(s *schema.Schema, dependency schema.Object) []schema.Object {
	var dependents []schema.Object
	for _, view := range s.Views {
		if objectHasDependency(view.Deps, dependency) {
			dependents = append(dependents, view)
		}
	}
	for _, object := range s.Objects {
		if m, ok := object.(*MaterializedView); ok && objectHasDependency(m.Deps, dependency) {
			dependents = append(dependents, m)
		}
	}
	return dependents
}

func objectHasDependency(dependencies []schema.Object, target schema.Object) bool {
	for _, dependency := range dependencies {
		if sameSchemaObject(dependency, target) {
			return true
		}
	}
	return false
}

func matchingSchemaObject(s *schema.Schema, object schema.Object) (schema.Object, bool) {
	switch object := object.(type) {
	case *schema.View:
		return s.View(object.Name)
	case *MaterializedView:
		return findMaterializedView(s, object.Name)
	default:
		return nil, false
	}
}

func objectReplacementIndex(replacements []objectReplacement, object schema.Object) int {
	for i := range replacements {
		if sameSchemaObject(replacements[i].from, object) {
			return i
		}
	}
	return -1
}

func changedSchemaObject(change schema.Change) schema.Object {
	switch change := change.(type) {
	case *schema.AddView:
		return change.V
	case *schema.DropView:
		return change.V
	case *schema.ModifyView:
		return change.From
	case *schema.AddObject:
		return change.O
	case *schema.DropObject:
		return change.O
	case *schema.ModifyObject:
		return change.From
	default:
		return nil
	}
}

func sameSchemaObject(a, b schema.Object) bool {
	switch a := a.(type) {
	case *schema.View:
		b, ok := b.(*schema.View)
		return ok && sameViewObject(a, b)
	case *MaterializedView:
		b, ok := b.(*MaterializedView)
		return ok && sameMaterializedView(a, b)
	default:
		return a == b
	}
}

func objectSchema(object schema.Object) *schema.Schema {
	switch object := object.(type) {
	case *schema.View:
		return object.Schema
	case *MaterializedView:
		return object.Schema
	default:
		return nil
	}
}

func (s *state) addMaterializedView(source schema.Change, m *MaterializedView) error {
	if err := validateMaterializedView(m); err != nil {
		return err
	}
	create, err := s.createMaterializedView(m)
	if err != nil {
		return err
	}
	drop := s.Build("DROP MATERIALIZED VIEW").Table(m.table()).String()
	s.append(&migrate.Change{Cmd: create, Reverse: drop, Source: source})
	if materializedDistStyle(m) == "AUTO" {
		// CREATE MATERIALIZED VIEW does not accept DISTSTYLE AUTO. Redshift
		// exposes AUTO only as an ALTER transition, so preserve it explicitly.
		cmd := s.Build("ALTER MATERIALIZED VIEW").Table(m.table()).P("ALTER DISTSTYLE AUTO").String()
		reverse := s.Build("ALTER MATERIALIZED VIEW").Table(m.table()).P("ALTER DISTSTYLE EVEN").String()
		s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	}
	return s.comment("VIEW", s.Build("").Table(m.table()).String(), m.Attrs, "")
}

func (s *state) dropMaterializedView(source schema.Change, m *MaterializedView) error {
	if err := validateMaterializedView(m); err != nil {
		return err
	}
	create, err := s.createMaterializedView(m)
	if err != nil {
		return err
	}
	b := s.Build("DROP MATERIALIZED VIEW")
	if drop, ok := source.(*schema.DropObject); ok && sqlx.Has(drop.Extra, &schema.IfExists{}) {
		b.P("IF EXISTS")
	}
	b.Table(m.table())
	reverse := any(create)
	var reverseCommands []string
	if materializedDistStyle(m) == "AUTO" {
		reverseCommands = append(reverseCommands, create, s.Build("ALTER MATERIALIZED VIEW").Table(m.table()).P("ALTER DISTSTYLE AUTO").String())
	}
	if comment := viewCommentText(m.Attrs); comment != "" {
		if len(reverseCommands) == 0 {
			reverseCommands = append(reverseCommands, create)
		}
		reverseCommands = append(reverseCommands, s.Build("COMMENT ON VIEW").Table(m.table()).P("IS", quote(comment)).String())
	}
	if len(reverseCommands) > 0 {
		reverse = reverseCommands
	}
	s.append(&migrate.Change{Cmd: b.String(), Reverse: reverse, Source: source})
	return nil
}

func (s *state) modifyMaterializedView(source schema.Change, from, to *MaterializedView) error {
	if err := validateMaterializedView(from); err != nil {
		return err
	}
	if err := validateMaterializedView(to); err != nil {
		return err
	}
	if sqlx.BodyDefChanged(from.Def, to.Def) {
		return fmt.Errorf("redshift: materialized-view replacement was not expanded before planning")
	}
	table := to.table()
	if f, t := materializedDistStyle(from), materializedDistStyle(to); f != t || materializedDistKey(from) != materializedDistKey(to) {
		cmd, err := s.materializedDistributionCmd(table, t, materializedDistKey(to))
		if err != nil {
			return err
		}
		reverse, err := s.materializedDistributionCmd(table, f, materializedDistKey(from))
		if err != nil {
			return err
		}
		s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	}
	if fromKey, toKey := materializedSortKey(from), materializedSortKey(to); !sameSortKey(fromKey, toKey) {
		cmd, err := s.materializedSortKeyCmd(table, toKey)
		if err != nil {
			return err
		}
		reverse, err := s.materializedSortKeyCmd(table, fromKey)
		if err != nil {
			return err
		}
		s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	}
	if f, t := materializedOptions(from).AutoRefresh, materializedOptions(to).AutoRefresh; f != t {
		cmd := s.Build("ALTER MATERIALIZED VIEW").Table(table).P("AUTO REFRESH", yesNo(t)).String()
		reverse := s.Build("ALTER MATERIALIZED VIEW").Table(table).P("AUTO REFRESH", yesNo(f)).String()
		s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	}
	if change := sqlx.CommentDiff(from.Attrs, to.Attrs); change != nil {
		return s.commentChange("VIEW", s.Build("").Table(table).String(), change, source)
	}
	return nil
}

func (s *state) createMaterializedView(m *MaterializedView) (string, error) {
	b := s.Build("CREATE MATERIALIZED VIEW").Table(m.table())
	style := materializedDistStyle(m)
	// AUTO is an ALTER-only state for materialized views. The add path follows
	// this default-EVEN CREATE with ALTER DISTSTYLE AUTO.
	if style != "EVEN" && style != "AUTO" {
		b.P("DISTSTYLE", style)
	}
	if key := materializedDistKey(m); key != "" {
		b.P("DISTKEY")
		b.Wrap(func(b *sqlx.Builder) { b.Ident(key) })
	}
	if key := materializedSortKey(m); key.Type != "NONE" {
		b.P("SORTKEY")
		b.Wrap(func(b *sqlx.Builder) {
			for i, column := range key.Columns {
				if i > 0 {
					b.Comma()
				}
				b.Ident(column.Name)
			}
		})
	}
	if materializedOptions(m).AutoRefresh {
		b.P("AUTO REFRESH YES")
	}
	return b.P("AS").P(sqlx.TrimViewExtra(m.Def)).String(), nil
}

func (s *state) materializedDistributionCmd(table *schema.Table, style, key string) (string, error) {
	b := s.Build("ALTER MATERIALIZED VIEW").Table(table).P("ALTER DISTSTYLE")
	switch style {
	case "AUTO", "EVEN", "ALL":
		b.P(style)
	case "KEY":
		if key == "" {
			return "", fmt.Errorf("redshift: DISTSTYLE KEY requires a DISTKEY")
		}
		b.P("KEY DISTKEY").Ident(key)
	default:
		return "", fmt.Errorf("redshift: unsupported materialized-view distribution style %q", style)
	}
	return b.String(), nil
}

func (s *state) materializedSortKeyCmd(table *schema.Table, key *SortKey) (string, error) {
	b := s.Build("ALTER MATERIALIZED VIEW").Table(table)
	if key.Type == "NONE" {
		return b.P("ALTER SORTKEY NONE").String(), nil
	}
	if !strings.EqualFold(key.Type, "COMPOUND") || len(key.Columns) == 0 {
		return "", fmt.Errorf("redshift: invalid materialized-view sort key")
	}
	b.P("ALTER COMPOUND SORTKEY")
	b.Wrap(func(b *sqlx.Builder) {
		for i, column := range key.Columns {
			if i > 0 {
				b.Comma()
			}
			b.Ident(column.Name)
		}
	})
	return b.String(), nil
}

func yesNo(v bool) string {
	if v {
		return "YES"
	}
	return "NO"
}

func (s *state) alterDistribution(mod *schema.ModifyTable, from, to *distribution, source schema.Change) error {
	if target := tableDistribution(mod.T); !strings.EqualFold(target.Style, to.Style) || target.Key != to.Key {
		return fmt.Errorf("redshift: distribution change does not match target table state")
	}
	if strings.EqualFold(sortKey(mod.T).Type, "INTERLEAVED") {
		return fmt.Errorf("redshift: altering distribution is not supported for tables with interleaved sort keys")
	}
	cmd, err := s.distributionCmd(mod.T, to)
	if err != nil {
		return err
	}
	reverse, err := s.distributionCmd(mod.T, from)
	if err != nil {
		return err
	}
	s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	return nil
}

func (s *state) distributionCmd(t *schema.Table, d *distribution) (string, error) {
	b := s.Build("ALTER TABLE").Table(t).P("ALTER DISTSTYLE")
	switch strings.ToUpper(d.Style) {
	case "AUTO", "EVEN", "ALL":
		b.P(strings.ToUpper(d.Style))
	case "KEY":
		if d.Key == "" {
			return "", fmt.Errorf("redshift: DISTSTYLE KEY requires a DISTKEY column")
		}
		b.P("KEY DISTKEY").Ident(d.Key)
	default:
		return "", fmt.Errorf("redshift: invalid distribution style %q", d.Style)
	}
	return b.String(), nil
}

func (s *state) alterSortKey(mod *schema.ModifyTable, from, to *SortKey, source schema.Change) error {
	if !sameSortKey(sortKey(mod.T), to) {
		return fmt.Errorf("redshift: sort-key change does not match target table state")
	}
	cmd, err := s.sortKeyCmd(mod.T, to)
	if err != nil {
		return err
	}
	change := &migrate.Change{Cmd: cmd, Source: source}
	// Redshift cannot alter a compound or automatic sort key back to an
	// interleaved sort key, so this transition has no truthful reverse.
	if !strings.EqualFold(from.Type, "INTERLEAVED") {
		if change.Reverse, err = s.sortKeyCmd(mod.T, from); err != nil {
			return err
		}
	}
	s.append(change)
	return nil
}

func (s *state) sortKeyCmd(t *schema.Table, k *SortKey) (string, error) {
	b := s.Build("ALTER TABLE").Table(t)
	switch strings.ToUpper(k.Type) {
	case "AUTO":
		b.P("ALTER SORTKEY AUTO")
	case "COMPOUND":
		if len(k.Columns) == 0 {
			return "", fmt.Errorf("redshift: COMPOUND SORTKEY requires columns")
		}
		b.P("ALTER COMPOUND SORTKEY")
		b.Wrap(func(b *sqlx.Builder) {
			for i, c := range k.Columns {
				if i > 0 {
					b.Comma()
				}
				b.Ident(c.Name)
			}
		})
	case "INTERLEAVED":
		return "", fmt.Errorf("redshift: ALTER TABLE cannot create an interleaved sort key")
	default:
		return "", fmt.Errorf("redshift: invalid sort-key type %q", k.Type)
	}
	return b.String(), nil
}

func (s *state) alterEncoding(mod *schema.ModifyTable, c *schema.ModifyColumn) error {
	if target, ok := mod.T.Column(c.To.Name); !ok || target != c.To {
		return fmt.Errorf("redshift: column %q does not belong to target table %q", c.To.Name, mod.T.Name)
	}
	if strings.EqualFold(sortKey(mod.T).Type, "INTERLEAVED") {
		return fmt.Errorf("redshift: altering column encoding is not supported for tables with interleaved sort keys")
	}
	var to Encoding
	if !sqlx.Has(c.To.Attrs, &to) {
		return fmt.Errorf("redshift: resetting a column encoding requires table-level ENCODE AUTO support")
	}
	if err := validateEncoding(to.Type); err != nil {
		return err
	}
	cmd := s.Build("ALTER TABLE").Table(mod.T).
		P("ALTER COLUMN").Ident(c.To.Name).
		P("ENCODE", strings.ToUpper(to.Type)).
		String()
	// Inspection exposes physical encodings but not whether ENCODE AUTO selected
	// them. Do not claim a reverse that may fail to restore automatic management.
	s.append(&migrate.Change{Cmd: cmd, Source: c})
	return nil
}

func (s *state) alterVarchar(mod *schema.ModifyTable, c *schema.ModifyColumn) error {
	target, ok := mod.T.Column(c.To.Name)
	if !ok || target != c.To {
		return fmt.Errorf("redshift: column %q does not belong to target table %q", c.To.Name, mod.T.Name)
	}
	from, fok := c.From.Type.Type.(*schema.StringType)
	to, tok := c.To.Type.Type.(*schema.StringType)
	if !fok || !tok || canonicalType(from.T) != "character varying" || canonicalType(to.T) != "character varying" {
		return fmt.Errorf("redshift: ALTER COLUMN TYPE supports only VARCHAR size changes")
	}
	fromSize, toSize := varcharSize(from), varcharSize(to)
	if toSize <= fromSize {
		return fmt.Errorf("redshift: VARCHAR size can only increase safely (%d -> %d)", fromSize, toSize)
	}
	if toSize > 65535 {
		return fmt.Errorf("redshift: VARCHAR size %d exceeds the maximum of 65535 bytes", toSize)
	}
	if c.From.Default != nil {
		return fmt.Errorf("redshift: cannot alter VARCHAR column %q with a default", c.From.Name)
	}
	var enc Encoding
	if sqlx.Has(c.From.Attrs, &enc) {
		switch strings.ToUpper(enc.Type) {
		case "BYTEDICT", "RUNLENGTH", "TEXT255", "TEXT32K":
			return fmt.Errorf("redshift: cannot alter VARCHAR column %q with %s encoding", c.From.Name, strings.ToUpper(enc.Type))
		}
	}
	if columnConstrained(mod.T, c.To) || len(c.From.Indexes) > 0 || len(c.From.ForeignKeys) > 0 {
		return fmt.Errorf("redshift: cannot alter constrained VARCHAR column %q", c.From.Name)
	}
	cmd := s.Build("ALTER TABLE").Table(mod.T).
		P("ALTER COLUMN").Ident(c.To.Name).
		P("TYPE", fmt.Sprintf("character varying(%d)", toSize)).
		String()
	s.append(&migrate.Change{Cmd: cmd, Source: c})
	// Redshift rejects this operation inside a transaction block. Widening has
	// no safe reverse because rows may use the newly available width.
	s.Transactional = false
	return nil
}

func varcharSize(t *schema.StringType) int {
	if t.Size == 0 {
		return 256
	}
	return t.Size
}

func columnConstrained(t *schema.Table, c *schema.Column) bool {
	if t.PrimaryKey != nil {
		for _, p := range t.PrimaryKey.Parts {
			if p.C == c {
				return true
			}
		}
	}
	for _, idx := range t.Indexes {
		for _, p := range idx.Parts {
			if p.C == c {
				return true
			}
		}
	}
	for _, fk := range t.ForeignKeys {
		for _, fc := range fk.Columns {
			if fc == c {
				return true
			}
		}
	}
	return false
}

func (s *state) column(b *sqlx.Builder, c *schema.Column) error {
	if err := validateColumnAttrs(c); err != nil {
		return err
	}
	t, err := FormatType(c.Type.Type)
	if err != nil {
		return err
	}
	b.Ident(c.Name).P(t)
	if id, ok := identity(c.Attrs); ok {
		if strings.EqualFold(id.Generation, "BY DEFAULT") {
			b.P("GENERATED BY DEFAULT AS IDENTITY")
		} else {
			b.P("IDENTITY")
		}
		b.P(fmt.Sprintf("(%d, %d)", id.Seed, id.Step))
	}
	if c.Default != nil {
		switch d := c.Default.(type) {
		case *schema.RawExpr:
			b.P("DEFAULT", d.X)
		case *schema.Literal:
			b.P("DEFAULT", literal(c.Type.Type, d.V))
		default:
			return fmt.Errorf("redshift: unsupported default expression %T", c.Default)
		}
	}
	if !c.Type.Null {
		b.P("NOT NULL")
	}
	var e Encoding
	if sqlx.Has(c.Attrs, &e) {
		b.P("ENCODE", strings.ToUpper(e.Type))
	}
	if hasDistKey(c.Attrs) {
		b.P("DISTKEY")
	}
	return nil
}

func validateColumnAttrs(c *schema.Column) error {
	for _, attr := range c.Attrs {
		switch attr.(type) {
		case *Encoding, *DistributionKey, *Identity, *schema.Comment, *schema.Pos:
		default:
			return fmt.Errorf("redshift: unsupported column attribute %T", attr)
		}
	}
	var e Encoding
	if sqlx.Has(c.Attrs, &e) {
		if err := validateEncoding(e.Type); err != nil {
			return err
		}
	}
	if id, ok := identity(c.Attrs); ok {
		if c.Default != nil {
			return fmt.Errorf("redshift: identity column %q cannot define a default", c.Name)
		}
		if c.Type.Null {
			return fmt.Errorf("redshift: identity column %q must be NOT NULL", c.Name)
		}
		if id.Step == 0 {
			return fmt.Errorf("redshift: identity column %q requires a non-zero step", c.Name)
		}
		if g := identityGeneration(id.Generation); g != "ALWAYS" && g != "BY DEFAULT" {
			return fmt.Errorf("redshift: invalid identity generation %q", id.Generation)
		}
		t, err := FormatType(c.Type.Type)
		if err != nil {
			return err
		}
		if t != "integer" && t != "bigint" {
			return fmt.Errorf("redshift: identity column %q must use an integer type", c.Name)
		}
	}
	return nil
}

func (s *state) dropConstraint(mod *schema.ModifyTable, name string) {
	b := s.Build("ALTER TABLE").Table(mod.T).P("DROP CONSTRAINT").Ident(name)
	s.append(&migrate.Change{Cmd: b.String(), Source: mod})
}

func (s *state) foreignKey(b *sqlx.Builder, fk *schema.ForeignKey) error {
	if err := validateForeignKey(fk); err != nil {
		return err
	}
	if fk.OnUpdate != "" && fk.OnUpdate != schema.NoAction || fk.OnDelete != "" && fk.OnDelete != schema.NoAction {
		return fmt.Errorf("redshift: foreign-key referential actions are not supported")
	}
	if fk.Symbol != "" {
		b.P("CONSTRAINT").Ident(fk.Symbol)
	}
	b.P("FOREIGN KEY")
	indexColumns(b, fk.Columns)
	b.P("REFERENCES").RefTable(fk.Table, fk.RefTable)
	indexColumns(b, fk.RefColumns)
	return nil
}

func (s *state) comment(kind, ident string, attrs []schema.Attr, previous string) error {
	var c schema.Comment
	if !sqlx.Has(attrs, &c) {
		return nil
	}
	cmd := s.Build("COMMENT ON", kind).P(ident, "IS", quote(c.Text)).String()
	reverse := s.Build("COMMENT ON", kind).P(ident, "IS", nullableQuote(previous)).String()
	s.append(&migrate.Change{Cmd: cmd, Reverse: reverse})
	return nil
}

func (s *state) commentChange(kind, ident string, change schema.Change, source schema.Change) error {
	var from, to string
	switch c := change.(type) {
	case *schema.AddAttr:
		a, ok := c.A.(*schema.Comment)
		if !ok {
			return fmt.Errorf("redshift: unsupported schema attribute %T", c.A)
		}
		to = a.Text
	case *schema.DropAttr:
		a, ok := c.A.(*schema.Comment)
		if !ok {
			return fmt.Errorf("redshift: unsupported schema attribute %T", c.A)
		}
		from = a.Text
	case *schema.ModifyAttr:
		f, fok := c.From.(*schema.Comment)
		t, tok := c.To.(*schema.Comment)
		if !fok || !tok {
			return fmt.Errorf("redshift: unsupported schema attribute change %T -> %T", c.From, c.To)
		}
		from, to = f.Text, t.Text
	default:
		return fmt.Errorf("redshift: unsupported schema change %T", change)
	}
	cmd := s.Build("COMMENT ON", kind).P(ident, "IS", nullableQuote(to)).String()
	reverse := s.Build("COMMENT ON", kind).P(ident, "IS", nullableQuote(from)).String()
	s.append(&migrate.Change{Cmd: cmd, Reverse: reverse, Source: source})
	return nil
}

func (s *state) Build(phrases ...string) *sqlx.Builder {
	b := &sqlx.Builder{QuoteOpening: '"', QuoteClosing: '"', Schema: s.SchemaQualifier, Indent: s.Indent}
	return b.P(phrases...)
}

func (s *state) append(c *migrate.Change) { s.Changes = append(s.Changes, c) }

func validateTableAttrs(t *schema.Table) error {
	for _, attr := range t.Attrs {
		switch attr.(type) {
		case *DistributionStyle, *SortKey, *schema.Comment, *schema.Pos:
		case *schema.Check:
			return fmt.Errorf("redshift: CHECK constraints are not supported")
		default:
			return fmt.Errorf("redshift: unsupported table attribute %T", attr)
		}
	}
	d := distStyle(t)
	if d != "AUTO" && d != "EVEN" && d != "KEY" && d != "ALL" {
		return fmt.Errorf("redshift: invalid distribution style %q", d)
	}
	var keys int
	for _, c := range t.Columns {
		if hasDistKey(c.Attrs) {
			keys++
		}
	}
	if d == "KEY" && keys != 1 {
		return fmt.Errorf("redshift: DISTSTYLE KEY requires exactly one DISTKEY column")
	}
	if d != "KEY" && keys > 0 {
		return fmt.Errorf("redshift: DISTKEY requires DISTSTYLE KEY")
	}
	k := sortKey(t)
	kind := strings.ToUpper(k.Type)
	if kind != "AUTO" && kind != "COMPOUND" && kind != "INTERLEAVED" {
		return fmt.Errorf("redshift: invalid sort-key type %q", k.Type)
	}
	if kind != "AUTO" && len(k.Columns) == 0 {
		return fmt.Errorf("redshift: %s SORTKEY requires columns", kind)
	}
	if kind == "AUTO" && len(k.Columns) > 0 {
		return fmt.Errorf("redshift: AUTO SORTKEY does not accept columns")
	}
	if kind == "INTERLEAVED" && len(k.Columns) > 8 {
		return fmt.Errorf("redshift: INTERLEAVED SORTKEY supports at most 8 columns")
	}
	if kind == "COMPOUND" && len(k.Columns) > 400 {
		return fmt.Errorf("redshift: COMPOUND SORTKEY supports at most 400 columns")
	}
	for _, c := range k.Columns {
		if tc, ok := t.Column(c.Name); !ok || tc != c {
			return fmt.Errorf("redshift: SORTKEY column %q does not belong to table %q", c.Name, t.Name)
		}
	}
	if t.PrimaryKey != nil {
		if err := validatePrimaryKey(t, t.PrimaryKey); err != nil {
			return err
		}
	}
	return nil
}

func validateEncoding(v string) error {
	switch strings.ToUpper(v) {
	case "AZ64", "BYTEDICT", "DELTA", "DELTA32K", "LZO", "MOSTLY8", "MOSTLY16", "MOSTLY32", "RAW", "RUNLENGTH", "TEXT255", "TEXT32K", "ZSTD":
		return nil
	default:
		return fmt.Errorf("redshift: invalid column encoding %q", v)
	}
}

func validatePrimaryKey(t *schema.Table, idx *schema.Index) error {
	if !idx.Unique {
		return fmt.Errorf("redshift: PRIMARY KEY must be unique")
	}
	if hasUnsupportedAttrs(idx.Attrs) {
		return fmt.Errorf("redshift: PRIMARY KEY has unsupported attributes")
	}
	if err := validateKeyColumns(t, idx, "PRIMARY KEY"); err != nil {
		return err
	}
	for _, p := range idx.Parts {
		if p.C.Type == nil || p.C.Type.Null {
			return fmt.Errorf("redshift: PRIMARY KEY columns must be NOT NULL")
		}
	}
	return nil
}

func validateUnique(t *schema.Table, idx *schema.Index) error {
	if !idx.Unique {
		return fmt.Errorf("redshift: secondary indexes are not supported")
	}
	if hasUnsupportedAttrs(idx.Attrs) {
		return fmt.Errorf("redshift: UNIQUE constraint %q has unsupported attributes", idx.Name)
	}
	return validateKeyColumns(t, idx, "UNIQUE constraint "+fmt.Sprintf("%q", idx.Name))
}

func validateKeyColumns(t *schema.Table, idx *schema.Index, kind string) error {
	if len(idx.Parts) == 0 {
		return fmt.Errorf("redshift: %s requires columns", kind)
	}
	for _, p := range idx.Parts {
		if p.C == nil || p.X != nil || p.Desc || len(p.Attrs) > 0 {
			return fmt.Errorf("redshift: %s supports only plain columns", kind)
		}
		if c, ok := t.Column(p.C.Name); !ok || c != p.C {
			return fmt.Errorf("redshift: %s column %q does not belong to table %q", kind, p.C.Name, t.Name)
		}
	}
	return nil
}

func validateForeignKey(fk *schema.ForeignKey) error {
	if fk.Table == nil || fk.RefTable == nil {
		return fmt.Errorf("redshift: foreign key %q requires source and referenced tables", fk.Symbol)
	}
	if len(fk.Columns) == 0 || len(fk.Columns) != len(fk.RefColumns) {
		return fmt.Errorf("redshift: foreign key %q requires matching source and referenced columns", fk.Symbol)
	}
	if hasUnsupportedAttrs(fk.Attrs) {
		return fmt.Errorf("redshift: foreign key %q has unsupported attributes", fk.Symbol)
	}
	for i, c := range fk.Columns {
		if tc, ok := fk.Table.Column(c.Name); !ok || tc != c {
			return fmt.Errorf("redshift: foreign-key column %q does not belong to table %q", c.Name, fk.Table.Name)
		}
		rc := fk.RefColumns[i]
		if tc, ok := fk.RefTable.Column(rc.Name); ok && tc != rc {
			return fmt.Errorf("redshift: referenced column %q does not belong to table %q", rc.Name, fk.RefTable.Name)
		}
	}
	return nil
}

func hasUnsupportedAttrs(attrs []schema.Attr) bool {
	for _, attr := range attrs {
		if _, ok := attr.(*schema.Pos); !ok {
			return true
		}
	}
	return false
}

func constraintName(b *sqlx.Builder, name string) {
	if name != "" {
		b.P("CONSTRAINT").Ident(name)
	}
}

func indexParts(b *sqlx.Builder, parts []*schema.IndexPart) {
	b.Wrap(func(b *sqlx.Builder) {
		for i, p := range parts {
			if i > 0 {
				b.Comma()
			}
			b.Ident(p.C.Name)
		}
	})
}

func indexColumns(b *sqlx.Builder, columns []*schema.Column) {
	b.Wrap(func(b *sqlx.Builder) {
		for i, c := range columns {
			if i > 0 {
				b.Comma()
			}
			b.Ident(c.Name)
		}
	})
}

func literal(t schema.Type, value string) string {
	switch t.(type) {
	case *schema.BoolType, *schema.IntegerType, *schema.FloatType, *schema.DecimalType:
		return value
	default:
		return quote(value)
	}
}

func quote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
func nullableQuote(v string) string {
	if v == "" {
		return "NULL"
	}
	return quote(v)
}
