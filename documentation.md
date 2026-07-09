# Postgres Driver Support Documentation

This document explains the production-grade view, materialized view, function, sequence, trigger, and domain support added to the Postgres driver path. It focuses on how these objects move through Atlas from database inspection, into the internal schema model, through diffing, migration planning, SQL generation, and HCL/SQLSpec serialization.

The current implemented scope is ordinary Postgres views, materialized views, ordinary Postgres functions, standalone Postgres sequences, ordinary table/view triggers, and standalone Postgres domains. Extensions, procedures, refresh policy, and ownership/permission handling are separate follow-up areas.

## Scope

Implemented:

- First-class schema changes for views:
  - `schema.AddView`
  - `schema.DropView`
  - `schema.ModifyView`
  - `schema.RenameView`
- Postgres inspection of ordinary views.
- Postgres inspection of view columns.
- Postgres inspection and SQLSpec support for native view options:
  - `security_barrier`
  - `security_invoker`
  - `check_option`
- Generic diff support for adding, dropping, and modifying views.
- Generic sorting support for declared and catalog-inferred dependencies.
- Postgres migration planning for creating, dropping, replacing, and renaming views.
- SQLSpec/HCL support for `view` blocks.
- Dev database normalization support for creating views in dev schemas.
- Exclusion support for views.
- Tests for inspect, diff, migration planning, and SQLSpec round trips.
- Driver-specific Postgres materialized view objects:
  - inspection through `InspectViews`
  - column and index inspection
  - diff through `AddObject`, `DropObject`, and `ModifyObject`
  - migration planning through `CREATE MATERIALIZED VIEW`, `DROP MATERIALIZED VIEW`, and index DDL
  - SQLSpec/HCL `materialized_view` blocks
  - dependency ordering with tables, views, functions, and other materialized views
- Driver-specific Postgres function objects:
  - inspection through `InspectFuncs`
  - diff through `AddObject`, `DropObject`, and `ModifyObject`
  - migration planning through `CREATE FUNCTION`, `CREATE OR REPLACE FUNCTION`, and `DROP FUNCTION`
  - SQLSpec/HCL `function` blocks
- Function options for:
  - `COST`
  - `ROWS`
  - `PARALLEL`
  - function-local `SET` clauses
- Standalone Postgres sequence objects:
  - inspection through `InspectObjects`
  - diff through `AddObject`, `DropObject`, and `ModifyObject`
  - migration planning through `CREATE SEQUENCE`, `ALTER SEQUENCE`, and `DROP SEQUENCE`
  - SQLSpec/HCL `sequence` blocks
- Standalone Postgres domain objects:
  - inspection through `InspectTypes`
  - diff through `AddObject`, `DropObject`, and `ModifyObject`
  - migration planning through `CREATE DOMAIN`, `ALTER DOMAIN`, and `DROP DOMAIN`
  - default, nullability, check constraints, comments, and HCL `domain` blocks
  - dependency ordering before tables/functions that use the domain
- Table-owned trigger support:
  - inspection through `InspectTriggers`
  - diff through `AddTrigger`, `DropTrigger`, and `ModifyTrigger`
  - migration planning through `CREATE TRIGGER` and `DROP TRIGGER`
  - SQLSpec/HCL `trigger` blocks
- Catalog-backed dependency inference for views, functions, and triggers.

Not implemented in this pass:

- Materialized view refresh policy.
- View ownership, grants, and privileges.
- Procedures.
- Function ownership, grants, privileges, support functions, leakproof, and transforms.
- Extensions as first-class `schema.Object` structs.
- Sequence ownership and privileges.
- Domain ownership, privileges, `OWNED BY`, and base-type alteration.

## Data Model

Atlas already had a `schema.View` type in `sql/schema/schema.go`.

The view model is:

```go
type View struct {
    Name    string
    Schema  *Schema
    Def     string
    Columns []*Column
    Attrs   []Attr
    Deps    []Object
}
```

The added work makes this existing model participate in the same lifecycle as tables.

Important helpers:

- `schema.NewView(name, def)` creates a view.
- `(*schema.View).SetSchema(s)` assigns the parent schema.
- `(*schema.View).SetComment(c)` stores a `schema.Comment`.
- `(*schema.View).AddAttrs(attrs...)` attaches view-specific attributes.
- `(*schema.View).AddColumns(columns...)` attaches inspected view columns.
- `(*schema.View).AddDeps(objects...)` records dependencies.
- `(*schema.Schema).AddViews(views...)` attaches views to a schema.
- `(*schema.Schema).View(name)` finds a view by name.

## Inspect Flow

Inspection is the path from a live Postgres database into Atlas's `schema.Realm` or `schema.Schema`.

The relevant files are:

- `sql/schema/inspect.go`
- `sql/internal/sqlx/sqlx.go`
- `sql/postgres/inspect.go`
- `sql/postgres/inspect_test.go`

### Inspect Mode

Views are controlled by `schema.InspectViews`.

Default inspection mode is computed by `sqlx.ModeInspectSchema` and `sqlx.ModeInspectRealm`. When inspect options are nil or empty, Atlas uses a broad default mode that includes views:

```go
schema.InspectSchemas |
schema.InspectTables |
schema.InspectViews |
schema.InspectFuncs |
...
```

That means calls like these should include views:

```go
drv.InspectSchema(ctx, "public", nil)
drv.InspectRealm(ctx, nil)
```

Views are skipped only when a caller narrows the mode explicitly:

```go
drv.InspectSchema(ctx, "public", &schema.InspectOptions{
    Mode: schema.InspectTables,
})
```

In that example, only tables are requested, so views are not queried.

### InspectSchema

`sql/postgres/inspect.go` wires views into schema inspection:

```go
if mode.Is(schema.InspectViews) {
    if err := i.views(ctx, r); err != nil {
        return nil, err
    }
}
```

This runs after schema discovery and table inspection. It receives a realm containing the target schema, then fills `Schema.Views`.

### InspectRealm

Realm inspection uses the same view query, but across all selected schemas:

```go
if mode.Is(schema.InspectViews) {
    if err := i.views(ctx, r); err != nil {
        return nil, err
    }
}
```

### Query

The Postgres view query is `viewsQuery` in `sql/postgres/inspect.go`.

It reads from Postgres catalogs and returns:

- schema name
- view name
- normalized view definition from `pg_get_viewdef`
- optional comment
- optional `reloptions`

The query currently targets ordinary views with:

```sql
c.relkind = 'v'
```

That intentionally excludes materialized views, which use `relkind = 'm'`.

The query also excludes extension-owned views by checking `pg_depend`, matching the existing Atlas pattern for avoiding objects managed by extensions.

After views are loaded, Atlas queries `information_schema.columns`/`pg_attribute` for the view names and populates `View.Columns` using the same type parsing path used for table columns.

### Conversion

Rows are converted like this:

```go
v := schema.NewView(name, def)
s.AddViews(v)
if comment.Valid {
    v.SetComment(comment.String)
}
if options.Valid {
    v.AddAttrs(&postgres.ViewOptions{...})
}
```

The result is a populated `schema.View` under the correct `schema.Schema`, including definition, comment, view options, and column metadata.

## Diff Flow

Diffing compares desired and current schemas and returns `schema.Change` values.

Relevant files:

- `sql/schema/migrate.go`
- `sql/internal/sqlx/diff.go`
- `sql/postgres/diff_test.go`

### Change Types

The generic schema change model now has:

```go
type AddView struct {
    V *View
}

type DropView struct {
    V *View
}

type ModifyView struct {
    From *View
    To   *View
}

type RenameView struct {
    From *View
    To   *View
}
```

These are first-class `schema.Change` implementations.

### Schema Diff

`sql/internal/sqlx/diff.go` compares `Schema.Views` alongside `Schema.Tables`.

Behavior:

- View exists only in desired schema: emit `schema.AddView`.
- View exists only in current schema: emit `schema.DropView`.
- View exists in both and definition changed: emit `schema.ModifyView`.
- View exists in both and attributes changed: emit `schema.ModifyView`.
- View exists in both and definition is equivalent: emit no change.

The definition comparison uses `BodyDefChanged`, which is the same style of body comparison used for database objects where whitespace and formatting can vary.

Current view diff does not yet detect renames automatically. `RenameView` exists so a caller can plan it explicitly, but the generic diff currently treats rename as drop plus add.

### Add View Helper

Creating a new schema also emits view creation changes:

```go
func addViewChange(v *schema.View) []schema.Change {
    return []schema.Change{&schema.AddView{V: v}}
}
```

This keeps new schemas, dev normalization, and regular schema diffs aligned.

## Migration Planning Flow

Migration planning converts `schema.Change` values into executable SQL statements.

Relevant files:

- `sql/internal/sqlx/plan.go`
- `sql/postgres/migrate.go`
- `sql/postgres/migrate_test.go`

### Scope Checks

`sql/internal/sqlx/plan.go` now recognizes:

- `schema.AddView`
- `schema.ModifyView`
- `schema.DropView`

This matters for checks that determine whether a planned migration is in scope for the requested schema.

### Postgres State Planner

`sql/postgres/migrate.go` handles view changes in `state.plan`:

```go
case *schema.AddView:
    s.addView(c)
case *schema.ModifyView:
    s.modifyView(c)
case *schema.RenameView:
    s.renameView(c)
case *schema.DropView:
    s.dropView(c)
```

### Generated SQL

Create:

```sql
CREATE VIEW "public"."active_users" AS SELECT * FROM users WHERE active
```

Drop:

```sql
DROP VIEW "public"."active_users"
```

Modify:

```sql
CREATE OR REPLACE VIEW "public"."active_users" AS SELECT * FROM users WHERE active
```

Create with options:

```sql
CREATE VIEW "public"."active_users" WITH (security_barrier = true, check_option = local) AS SELECT * FROM users WHERE active
```

Rename:

```sql
ALTER VIEW "public"."old_name" RENAME TO "new_name"
```

### Reversibility

For create/drop/modify operations, the planner adds reverse SQL when enough information exists:

- Add view reverse: `DROP VIEW ...`
- Drop view reverse: `CREATE VIEW ... AS ...`
- Modify view reverse: `CREATE OR REPLACE VIEW ... AS <old definition>`
- Rename view reverse: rename back to the original name

This follows the same pattern used by other Postgres migration changes.

## SQLSpec and HCL Flow

SQLSpec/HCL is the path between Atlas schema objects and HCL files.

Relevant files:

- `sql/sqlspec/sqlspec.go`
- `sql/internal/specutil/convert.go`
- `sql/internal/specutil/spec.go`
- `sql/postgres/sqlspec.go`
- `sql/postgres/driver.go`
- `sql/postgres/sqlspec_test.go`

### HCL Shape

Views are represented as top-level schema objects:

```hcl
schema "public" {}

view "active_users" {
  schema     = schema.public
  as         = "SELECT id FROM users WHERE active"
  comment    = "active users"
  security_barrier = true
  security_invoker = true
  check_option     = "local"
  depends_on = [table.users]
}
```

For multi-line definitions, the serializer can emit an indented heredoc:

```hcl
view "active_users" {
  schema = schema.public
  as = <<-SQL
    SELECT id
    FROM users
    WHERE active
    SQL
}
```

### SQLSpec Model

`sql/sqlspec/sqlspec.go` now defines:

```go
type View struct {
    Name      string
    Qualifier string
    Schema    *schemahcl.Ref
    As        cty.Value
    schemahcl.DefaultExtension
    Range *hcl.Range
}
```

It implements the same schema-object interface as tables and sequences:

- `Label()`
- `QualifierLabel()`
- `SetQualifier(q)`
- `SchemaRef()`

This allows the existing `specutil.QualifyObjects` helper to qualify duplicate view names across schemas.

### Registering HCL Resource

The view resource is registered globally:

```go
schemahcl.Register("view", &View{})
```

This allows HCL evaluation to decode `view` blocks into `sqlspec.View`.

### Common Spec Utility Support

`sql/internal/specutil` now carries views through the shared conversion layer.

`ScanDoc` includes:

```go
Views []*sqlspec.View
```

`ScanFuncs` includes:

```go
View ConvertViewFunc
```

`SchemaFuncs` includes:

```go
View ViewSpecFunc
```

This is important because Postgres, MySQL, SQLite, and future drivers all route through shared SQLSpec helpers. Without this shared support, adding `viewSpec` only in Postgres would not be enough.

### HCL to Schema

`specutil.Scan` now iterates over `doc.Views`.

For each `sqlspec.View`:

1. Resolve the `schema = schema.<name>` reference.
2. Find the matching `schema.Schema`.
3. Convert the spec with the driver-provided `View` converter.
4. Attach it using `s.AddViews(v)`.
5. Parse optional `depends_on`.

The common converter is:

```go
func View(spec *sqlspec.View, parent *schema.Schema) (*schema.View, error)
```

It validates that `as` exists and is a string value, then creates:

```go
schema.NewView(spec.Name, spec.As.AsString()).SetSchema(parent)
```

It also carries over:

- source position
- `comment`

### Schema to HCL

`specutil.FromSchema` now calls the driver-provided view spec function for every `s.Views`.

The common helper:

```go
func FromView(v *schema.View) (*sqlspec.View, error)
```

converts:

- `schema.View.Name` to `view "<name>"`
- `schema.View.Def` to `as`
- `schema.Comment` to `comment`
- `postgres.ViewOptions` to `security_barrier`, `security_invoker`, and `check_option`
- `schema.View.Deps` to `depends_on`

### Postgres Wiring

`sql/postgres/driver.go` wires the Postgres driver into shared SQLSpec conversion:

```go
specFuncs = &specutil.SchemaFuncs{
    Table: tableSpec,
    View:  viewSpec,
}

scanFuncs = &specutil.ScanFuncs{
    Table: convertTable,
    View:  convertView,
}
```

`sql/postgres/sqlspec.go` provides the thin Postgres wrappers:

```go
func convertView(spec *sqlspec.View, parent *schema.Schema) (*schema.View, error) {
    return specutil.View(spec, parent)
}

func viewSpec(v *schema.View) (*sqlspec.View, error) {
    return specutil.FromView(v)
}
```

The wrappers add Postgres-specific view options on top of the shared SQLSpec view conversion.

## Dev Database Normalization

Relevant file:

- `sql/internal/sqlx/dev.go`

Dev normalization now emits `AddView` changes after tables.

This matters because Atlas often normalizes desired state by applying it to a dev database, inspecting it back, and comparing the normalized result. Without creating views in the dev database, desired HCL containing views would lose those views during normalization.

The order is important:

1. Create schemas.
2. Create tables.
3. Create views.

Views usually depend on tables, so creating tables first keeps the simple path correct.

## Exclude Flow

Relevant file:

- `sql/schema/exclude.go`

Views can now be excluded like schema objects.

The exclude type is:

```go
typeV = "view"
```

This lets exclude patterns remove matching views from inspected schemas and realms.

Example intent:

```go
schema.ExcludeSchema(s, []string{"*.some_view"})
```

The exact matching behavior follows the existing Atlas exclude pattern implementation.

## Dependency Handling

Views support explicit HCL dependencies through `depends_on`.

Example:

```hcl
table "users" {
  schema = schema.public
  column "id" {
    type = int
  }
}

view "active_users" {
  schema     = schema.public
  as         = "SELECT id FROM users WHERE active"
  depends_on = [table.users]
}
```

During scan:

- `depends_on` references are parsed as HCL references.
- Table references resolve through the existing table lookup path.
- View references resolve through the new view lookup path.
- Resolved objects are added to `View.Deps`.

During marshal:

- `View.Deps` is emitted back as `depends_on`.
- Duplicate object names across schemas are qualified where needed.

Database inspection now infers catalog-backed dependencies from Postgres and appends them to `View.Deps`, `Function.Deps`, and `Trigger.Deps` when the referenced objects were included in the inspected realm.

The dependency sources are:

- views: `pg_rewrite` plus `pg_depend`
- functions: `pg_depend` references to known types and functions
- triggers: direct `pg_trigger.tgrelid` and `pg_trigger.tgfoid`

The planner sorts declared and inferred dependencies:

- `AddView` waits for its declared table/view/object dependencies.
- `AddObject` waits for driver-specific object dependencies such as function type/function deps.
- `AddTrigger` waits for its table and function.
- `DropTable` waits for declared dependent `DropView` changes.
- `DropObject` waits for dependent views, functions, and triggers to be dropped or modified first.
- `DropView` chains are ordered when one view declares a dependency on another.
- `DropSchema` waits for views in that schema to be dropped.

This is intentionally catalog-backed, not SQL-body parsing. If a function uses dynamic SQL or otherwise references objects Postgres does not expose through `pg_depend`, model it explicitly with HCL `depends_on`.

## Tests

The implementation is covered in these areas:

- `sql/postgres/inspect_test.go`
  - Verifies that inspection populates views, columns, options, functions, triggers, and inferred dependencies.
- `sql/postgres/diff_test.go`
  - Verifies add, drop, and modify view diff changes.
- `sql/postgres/migrate_test.go`
  - Verifies SQL planning for add, modify, drop, and rename view changes.
- `sql/postgres/sqlspec_test.go`
  - Verifies HCL to schema and schema to HCL view round trips.
- `sql/internal/sqlx/plan_test.go`
  - Verifies view and driver-object dependency sorting for add/drop changes.

Commands used for verification:

```sh
GOCACHE=/private/tmp/atlas-gocache go test ./sql/schema ./sql/internal/sqlx ./sql/internal/specutil ./sql/postgres
GOCACHE=/private/tmp/atlas-gocache go test ./sql/...
```

Both passed after the view support changes.

## End-to-End Example

Given HCL:

```hcl
schema "public" {}

table "users" {
  schema = schema.public
  column "id" {
    type = int
  }
  column "active" {
    type = bool
  }
}

view "active_users" {
  schema     = schema.public
  as         = "SELECT id FROM users WHERE active"
  depends_on = [table.users]
}
```

The flow is:

1. `schemahcl` decodes `view "active_users"` into `sqlspec.View`.
2. `specutil.Scan` resolves `schema.public`.
3. Postgres `convertView` calls `specutil.View`.
4. A `schema.View` is added to `schema.Schema.Views`.
5. Diff compares current and desired views.
6. If the view is missing, diff emits `schema.AddView`.
7. Postgres planner converts that to:

```sql
CREATE VIEW "public"."active_users" AS SELECT id FROM users WHERE active
```

If the database already has the view but with a different definition, diff emits `schema.ModifyView`, and the planner emits:

```sql
CREATE OR REPLACE VIEW "public"."active_users" AS SELECT id FROM users WHERE active
```

## Design Notes

The implementation intentionally uses `schema.View` directly instead of routing views through generic `schema.Object` changes.

Reason:

- Views are already a core schema concept.
- Tables and views both live directly under `schema.Schema`.
- First-class changes are easier to diff, plan, test, and reason about.
- Postgres has native DDL operations for views, so explicit change types map cleanly to SQL.

Generic `AddObject`-style handling remains useful for extension-specific or driver-specific objects, but ordinary views are common enough to deserve first-class support.

## Function Support

Functions are implemented as Postgres-specific schema objects, not as a global `schema.Function` type.

The object model is:

```go
type Function struct {
    schema.Object
    Name            string
    Schema          *schema.Schema
    Args            string
    Returns         string
    Lang            string
    Body            string
    Volatility      string
    SecurityDefiner bool
    Strict          bool
    Cost            *float64
    Rows            *float64
    Parallel        string
    Set             []FunctionSet
    Attrs           []schema.Attr
    Deps            []schema.Object
}

type FunctionSet struct {
    Name  string
    Value string
}
```

The key design choice is that function arguments are stored as a raw Postgres identity argument string, for example:

```text
n integer
```

or:

```text
integer, text
```

This avoids writing a brittle SQL argument parser and gives Postgres exactly the signature it needs for `DROP FUNCTION`.

### Function Inspect Flow

Functions are inspected when `schema.InspectFuncs` is enabled.

`InspectSchema` and `InspectRealm` both call the Postgres function inspector. The query reads from:

- `pg_proc`
- `pg_namespace`
- `pg_language`
- `pg_depend`

It returns:

- schema
- function name
- identity arguments from `pg_get_function_identity_arguments`
- result type from `pg_get_function_result`
- language
- body from `prosrc`
- volatility
- strict flag
- security definer flag
- cost from `pg_proc.procost`
- rows from `pg_proc.prorows`
- whether the function returns a set, used to suppress default `ROWS`
- parallel safety from `pg_proc.proparallel`
- local configuration from `pg_proc.proconfig`
- comment

Only ordinary functions are included:

```sql
p.prokind = 'f'
```

Procedures and aggregates are intentionally excluded for now.

Extension-owned functions are excluded using `pg_depend.deptype = 'e'`, matching the existing extension-owned object filtering pattern.

### Function Diff Flow

Functions are diffed as schema objects.

The identity key is:

```go
name + args
```

If name or identity arguments change, Atlas treats it as drop plus add.

If the identity is the same, Atlas emits `schema.ModifyObject` when any of these change:

- return type
- language
- volatility
- security definer flag
- strict flag
- cost
- rows
- parallel safety
- local SET clauses
- comment attrs
- function body, using `BodyDefChanged`

### Function Migration Flow

Add:

```sql
CREATE FUNCTION "public"."add_one" (n integer) RETURNS SETOF integer LANGUAGE "sql" IMMUTABLE STRICT PARALLEL SAFE COST 500 ROWS 50 SET search_path = 'public' AS 'SELECT n + 1'
```

Modify:

```sql
CREATE OR REPLACE FUNCTION "public"."add_one" (n integer) RETURNS integer LANGUAGE "sql" STABLE AS 'SELECT n + 1'
```

Drop:

```sql
DROP FUNCTION "public"."add_one" (n integer)
```

Comments:

```sql
COMMENT ON FUNCTION "public"."add_one" (n integer) IS 'adds one'
```

### Function HCL Shape

```hcl
schema "public" {}

function "add_one" {
  schema     = schema.public
  args       = "n integer"
  returns    = "SETOF integer"
  language   = "sql"
  as         = "SELECT n + 1"
  volatility = "immutable"
  strict     = true
  cost       = 500
  rows       = 50
  parallel   = "safe"
  comment    = "adds one"
  set "search_path" {
    value = "public"
  }
}
```

The `args` field is intentionally raw Postgres function identity syntax. This keeps the first implementation small and accurate for `CREATE FUNCTION` and `DROP FUNCTION`.

The driver suppresses Postgres defaults during inspection/HCL conversion:

- default `COST` is `100`, except C/internal language functions where it is `1`
- default `ROWS` is `1000`, and only matters for set-returning functions
- default `PARALLEL` is `UNSAFE`

That keeps generated HCL from filling up with default noise while still preserving non-default behavior.

## Sequence Support

Standalone sequences are implemented as Postgres-specific schema objects, not as a global `schema.Sequence` type.

The object model reuses the existing Postgres `Sequence` struct:

```go
type Sequence struct {
    schema.Object
    Name      string
    Schema    *schema.Schema
    Type      schema.Type
    Start     int64
    Increment int64
    Last      int64
    Cache     int64
    Min, Max  *int64
    Cycle     bool
    Attrs     []schema.Attr
}
```

The same struct is still used for identity/serial internals. Standalone sequence management uses the `Name`, `Schema`, `Type`, `Start`, `Increment`, `Min`, `Max`, `Cache`, `Cycle`, and `Attrs` fields.

### Sequence Inspection

Standalone sequences are inspected when `schema.InspectObjects` is enabled.

The query reads from:

- `pg_class`
- `pg_namespace`
- `pg_sequence`
- `pg_depend`

It includes only `pg_class.relkind = 'S'`.

It excludes:

- extension-owned sequences through `pg_depend.deptype = 'e'`
- serial and identity-owned sequences through `pg_depend.deptype IN ('a', 'i')`

That means table-owned implementation details do not appear as standalone managed objects.

### Sequence Diff Flow

Sequences are diffed as schema objects.

Identity key:

```go
name
```

Within a schema, Atlas emits:

- `schema.AddObject` when the sequence exists only in desired state
- `schema.DropObject` when the sequence exists only in current state
- `schema.ModifyObject` when sequence options or comments changed

Diffing is default-aware. For example, omitted HCL defaults compare equal to inspected Postgres defaults:

- type: `bigint`
- start: `1`
- increment: `1`
- cache: `1`
- min/max: Postgres defaults for the sequence type and direction
- cycle: `false`

### Sequence Migration Flow

Create:

```sql
CREATE SEQUENCE "public"."order_seq" AS integer START WITH 10 INCREMENT BY 5 MINVALUE 2 MAXVALUE 100 CACHE 3 CYCLE
```

Modify:

```sql
ALTER SEQUENCE "public"."order_seq" START WITH 20 INCREMENT BY 2
```

Drop:

```sql
DROP SEQUENCE "public"."order_seq"
```

Comments:

```sql
COMMENT ON SEQUENCE "public"."order_seq" IS 'order numbers'
```

### Sequence HCL Shape

```hcl
schema "public" {}

sequence "order_seq" {
  schema    = schema.public
  type      = "integer"
  start     = 10
  increment = 5
  min       = 2
  max       = 100
  cache     = 3
  cycle     = true
  comment   = "order numbers"
}
```

The `type` field is intentionally a string for sequences. Postgres only accepts sequence data types such as `smallint`, `integer`, and `bigint`; conversion still parses this string into a Postgres `schema.Type` internally.

## Domain Support

Domains are modeled as Postgres-specific schema objects using the existing `DomainType` model.

The core model is:

```go
type DomainType struct {
    Type    schema.Type
    T       string
    Schema  *schema.Schema
    Null    bool
    Default schema.Expr
    Checks  []*schema.Check
    Attrs   []schema.Attr
    Deps    []schema.Object
}
```

### Domain Inspection

Domain inspection is wired through `schema.InspectTypes`.

The query reads:

- `pg_type` for domain identity, base type, nullability, and default
- `pg_namespace` for schema ownership
- `pg_constraint` for domain check constraints
- `pg_depend` to skip extension-owned domains
- `obj_description` for comments

Inspection captures:

- domain name and schema
- base type from `format_type(t.typbasetype, t.typtypmod)`
- `NOT NULL` as `Null: false`
- default expression from `pg_get_expr(t.typdefaultbin, 0)`
- check constraints from `pg_constraint`
- comments
- dependencies on object-backed base types such as enums/domains/composites

### Domain Diff Flow

Domains are diffed as schema objects.

Behavior:

- domain exists only in desired state: `schema.AddObject`
- domain exists only in current state: `schema.DropObject`
- domain exists in both but default, nullability, checks, comments, or base type changed: `schema.ModifyObject`

Base-type changes are detected, but migration planning rejects them instead of silently dropping and recreating the domain. That is intentional because an existing domain can be used by table columns and functions.

### Domain Migration Flow

Create:

```sql
CREATE DOMAIN "public"."email" AS text DEFAULT 'unknown' NOT NULL CONSTRAINT "email_check" CHECK (VALUE LIKE '%@%')
```

Modify default:

```sql
ALTER DOMAIN "public"."email" SET DEFAULT 'unknown'
ALTER DOMAIN "public"."email" DROP DEFAULT
```

Modify nullability:

```sql
ALTER DOMAIN "public"."email" SET NOT NULL
ALTER DOMAIN "public"."email" DROP NOT NULL
```

Modify checks:

```sql
ALTER DOMAIN "public"."email" ADD CONSTRAINT "email_check" CHECK (VALUE LIKE '%@%')
ALTER DOMAIN "public"."email" DROP CONSTRAINT "email_check"
```

Drop:

```sql
DROP DOMAIN "public"."email"
```

Comments:

```sql
COMMENT ON DOMAIN "public"."email" IS 'email domain'
```

### Domain HCL Shape

```hcl
schema "public" {}

domain "email" {
  schema  = schema.public
  type    = text
  null    = false
  default = "'unknown'"
  comment = "email domain"

  check "email_check" {
    expr = "VALUE LIKE '%@%'"
  }
}
```

`domain.type` is registered with the Postgres type registry, so ordinary type expressions such as `text`, `integer`, and `varchar(255)` can be used directly.

If `null` is omitted in HCL, the domain follows the Postgres default and remains nullable.

### Domain Dependency Ordering

Domains participate in object dependency ordering.

Create order:

1. domain
2. table column using the domain
3. function that declares the domain as a dependency

Drop order is reversed where dependencies require it.

## Materialized View Support

Materialized views are modeled as Postgres-specific schema objects, not as ordinary `schema.View` values.

Reason:

- ordinary views do not own indexes
- Postgres materialized views can own indexes
- `schema.Index` is table-shaped, so the Postgres driver uses an internal table carrier for matview indexes without changing the core schema API

The core model is:

```go
type MaterializedView struct {
    Name    string
    Schema  *schema.Schema
    Def     string
    Columns []*schema.Column
    Indexes []*schema.Index
    Attrs   []schema.Attr
    Deps    []schema.Object
}
```

### Materialized View Inspection

Materialized view inspection is wired through `schema.InspectViews`.

Inspection reads:

- `pg_class` with `relkind = 'm'`
- `pg_namespace`
- `pg_get_viewdef`
- `obj_description`
- existing column inspection for matview columns
- existing index inspection for matview indexes
- `pg_depend`/`pg_rewrite` for dependencies

Extension-owned materialized views are skipped through the same `pg_depend deptype = 'e'` pattern used for views and tables.

### Materialized View Diff Flow

Materialized views are diffed as schema objects.

Behavior:

- exists only in desired state: `schema.AddObject`
- exists only in current state: `schema.DropObject`
- definition, columns, indexes, or comments changed: `schema.ModifyObject`

Index-only changes are planned as index DDL. Definition changes are planned as drop plus create because Postgres does not support `CREATE OR REPLACE MATERIALIZED VIEW`.

### Materialized View Migration Flow

Create:

```sql
CREATE MATERIALIZED VIEW "public"."active_mv" AS SELECT id FROM users WHERE active
```

Create index:

```sql
CREATE INDEX "active_mv_id_idx" ON "public"."active_mv" ("id")
```

Drop:

```sql
DROP MATERIALIZED VIEW "public"."active_mv"
```

Comments:

```sql
COMMENT ON MATERIALIZED VIEW "public"."active_mv" IS 'active snapshot'
```

Refresh behavior is intentionally not part of schema migration in this pass. Atlas should not assume whether a matview should be refreshed immediately, concurrently, manually, or by application orchestration.

### Materialized View HCL Shape

```hcl
schema "public" {}

table "users" {
  schema = schema.public
  column "id" {
    type = int
  }
}

materialized_view "active_mv" {
  schema     = schema.public
  as         = "SELECT id FROM users WHERE active"
  comment    = "active snapshot"
  depends_on = [table.users]

  column "id" {
    type = int
  }

  index "active_mv_id_idx" {
    columns = [column.id]
  }
}
```

### Materialized View Dependency Ordering

Create order is dependency-aware:

1. referenced tables/views/functions/materialized views
2. materialized view
3. materialized view indexes

Drop order is reversed where dependencies require it.

## Trigger Support

Triggers are modeled as table-owned schema elements and top-level HCL resources.

The core model is:

```go
type Trigger struct {
    Name       string
    Table      *Table
    Def        string
    ActionTime string
    Events     []string
    ForEach    string
    When       string
    Func       Object
    Args       []string
    Attrs      []Attr
    Deps       []Object
}
```

`Table.Triggers` is the source of truth. The top-level HCL block only exists to keep trigger definitions readable and to let the trigger reference both its table and function.

### Trigger Inspection

Postgres trigger inspection is wired through `schema.InspectTriggers`.

The query reads:

- `pg_trigger`
- `pg_class`
- `pg_namespace`
- `pg_proc`

It skips internal triggers with `NOT t.tgisinternal` and skips extension-owned triggers through `pg_depend`.

Inspection captures:

- trigger name
- parent table
- `tgtype` decoded into timing, events, and row/statement scope
- trigger function
- `TG_ARGV` arguments from `tgargs`
- optional `WHEN` clause
- full trigger definition from `pg_get_triggerdef(t.oid, false)`
- trigger comment
- non-default trigger enabled mode

### Trigger Diffing

Trigger diffing happens inside table diffing because trigger identity is table-local.

Behavior:

- trigger exists only in desired table: `schema.AddTrigger`
- trigger exists only in current table: `schema.DropTrigger`
- trigger exists in both but definition or metadata changed: `schema.ModifyTrigger`

Rename inference is not implemented. A renamed trigger is treated as drop plus add unless a caller explicitly uses `schema.RenameTrigger`.

### Trigger Migration Planning

Postgres does not support `CREATE OR REPLACE TRIGGER`.

Trigger modification is planned as:

```sql
DROP TRIGGER "touch" ON "public"."users";
CREATE TRIGGER "touch" BEFORE UPDATE ON "public"."users" FOR EACH ROW EXECUTE FUNCTION "public"."touch_user" ();
```

Create order is dependency-aware:

1. table
2. function
3. trigger

Drop order is reversed where needed:

1. trigger
2. function/table

### Trigger HCL Shape

```hcl
schema "public" {}

table "users" {
  schema = schema.public
  column "id" {
    type = int
  }
}

function "touch_user" {
  schema   = schema.public
  returns  = "trigger"
  language = "plpgsql"
  as       = "BEGIN RETURN NEW; END"
}

trigger "touch" {
  on      = table.users
  timing  = "before"
  events  = ["update"]
  each    = "row"
  execute = function.touch_user
  args    = ["updated_at"]
  when    = "OLD.updated_at IS DISTINCT FROM NEW.updated_at"
  comment = "touch timestamp"
}
```

The field is named `each` instead of `for_each` because `for_each` is reserved by `schemahcl`.

## Current Limitations and Follow-Ups

### Materialized Views

Materialized views now cover ordinary DDL, comments, columns, indexes, inspection, diffing, migration planning, HCL, and dependency ordering.

Still not modeled:

- refresh policy
- `WITH [NO] DATA`
- storage parameters and tablespace
- ownership and privileges
- rename inference

### View Attributes

Native view options are modeled for ordinary views:

- `security_barrier`
- `security_invoker`
- `check_option`

Other future view attributes, if needed, should follow the same path: inspect, schema attr, diff, SQLSpec, migration planning, and tests.

### Dependency Inference

Inspected objects populate dependencies from Postgres catalogs where the relationship is directly exposed:

- views/materialized views to tables/views/materialized views/functions through `pg_rewrite` and `pg_depend`
- functions to known types/functions through `pg_depend`
- triggers to their table and execute function through `pg_trigger`

Dependencies are only linked when the referenced object exists in the inspected realm. References to system objects, extension internals, uninspected schemas, or unsupported object types are skipped.

This does not parse function bodies. Dynamic SQL and dependencies Postgres does not record in `pg_depend` still need explicit HCL `depends_on`.

### Rename Detection

`schema.RenameView` exists and Postgres can plan it, but generic diff does not infer renames.

Current behavior for renamed views is drop plus add.

Rename inference would need heuristics such as matching identical definitions across removed and added views. That is intentionally not included yet because incorrect rename detection can be worse than a conservative drop/add plan.

### Function Follow-Ups

The function implementation covers ordinary function DDL, comments, cost, rows, parallel safety, strict/security-definer flags, and local `SET` clauses.

Still not modeled:

- `LEAKPROOF`
- `SUPPORT`
- `TRANSFORM`
- ownership and privileges
- procedures
- aggregates as managed function-like objects

### Sequence Follow-Ups

Standalone sequence support covers ordinary sequence DDL, comments, inspection, diffing, migration planning, and HCL.

Still not modeled:

- `OWNED BY` relationships as managed standalone sequence metadata
- sequence ownership and privileges
- current sequence values as migration state
- rename inference

### Domain Follow-Ups

Standalone domain support covers ordinary domain DDL, comments, inspection, diffing, migration planning, HCL, and dependency ordering with tables/functions.

Still not modeled:

- domain ownership and privileges
- `OWNED BY`
- unsafe automatic base-type rewrites
- rename inference

### Trigger Follow-Ups

The first trigger implementation covers ordinary table/view triggers with timing, events, row/statement scope, function execution, arguments, `WHEN`, comments, inspection, diffing, migration planning, and HCL.

Still not modeled:

- constraint triggers
- deferrable and initially deferred trigger options
- transition tables
- `UPDATE OF column` trigger columns
- trigger enable/disable migration planning for replica/always/disabled modes
- ownership and privileges
