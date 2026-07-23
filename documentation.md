# PostgreSQL Driver: Architecture, Support, and Verification

This document describes the PostgreSQL driver's current behavior in this repository. It is intended for maintainers who need to understand, review, or extend the driver without breaking round-trip fidelity across PostgreSQL versions.

The driver supports PostgreSQL 10 and later. Its core contract is:

```text
PostgreSQL catalogs
        |
        v
inspection -> schema model -> diff -> dependency ordering -> migration plan
                       ^                                      |
                       |                                      v
                       +------------ HCL/SQLSpec <---------- SQL
```

A feature is considered complete only when its information survives every applicable stage. Supporting a clause in generated SQL is not enough if inspection drops it, diffing misclassifies it, HCL cannot express it, or migration ordering makes it unsafe.

## Driver responsibilities

`sql/postgres` provides four closely related capabilities:

1. Inspect PostgreSQL catalogs into Atlas schema objects.
2. Encode and decode those objects through PostgreSQL HCL/SQLSpec.
3. Diff current and desired schemas using PostgreSQL semantics and defaults.
4. Plan ordered, reversible SQL where PostgreSQL permits a safe reverse operation.

The implementation deliberately uses PostgreSQL catalog state as the source of truth. It does not parse emitted SQL back into a model to recover information that inspection failed to capture.

### Main implementation areas

| Area | Primary files | Responsibility |
| --- | --- | --- |
| Connection and server capabilities | `driver.go` | Server version, schema binding, default table access method, normalization, locking, snapshots |
| Catalog inspection | `inspect.go` | Schemas, types, tables, views, materialized views, functions, sequences, triggers, dependencies |
| PostgreSQL diff semantics | `diff.go`, `materialized.go` | Default-aware equality, object identity, modification classification |
| Migration planning | `migrate.go` | SQL generation, version validation, reverse statements, dependency-safe replacements |
| HCL/SQLSpec | `sqlspec.go` | Resource conversion, references, attributes, explicit rejection of unsupported objects |
| Tests | `*_test.go`, `internal/integration/postgres_test.go` | Unit, planner, codec, and live PostgreSQL round trips |

## Inspection pipeline

`InspectRealm` and `InspectSchema` derive their work from `schema.InspectMode`. A zero mode means full inspection.

| Inspect mode | PostgreSQL resources |
| --- | --- |
| `InspectSchemas` | Schemas and schema comments |
| `InspectTypes` | Enums and domains, including comments and dependencies |
| `InspectTables` | Tables, columns, constraints, indexes, partitions, comments, and table attributes |
| `InspectViews` | Ordinary views and materialized views |
| `InspectFuncs` | Ordinary functions |
| `InspectObjects` | Standalone sequences |
| `InspectTriggers` | Non-internal table triggers |

Inspection order is intentional:

1. Types are loaded before columns and function dependencies are linked.
2. Tables are loaded before views, materialized views, and triggers.
3. Views and functions are loaded before catalog dependencies are resolved.
4. Triggers are loaded after their tables and functions exist in the realm.
5. Dependencies are linked only after the relevant object sets have been inspected.

Realm inspection temporarily clears `search_path`. This forces catalog formatting functions to return qualified user-defined types and avoids confusing same-named objects in different schemas. Schema-scoped comparison still treats an explicitly qualified type and the equivalent local unqualified type as equal.

Extension-owned objects are excluded where applicable through `pg_depend` with dependency type `e`. Internal triggers and table-owned serial/identity sequences are also excluded from the corresponding standalone object sets.

## Support matrix

The table below describes lifecycle support in this repository, not every feature PostgreSQL itself provides.

| Resource or feature | Inspect | HCL round trip | Diff | Plan SQL | Notes |
| --- | :---: | :---: | :---: | :---: | --- |
| Schemas and comments | Yes | Yes | Yes | Yes | Schema drops use `CASCADE` |
| Tables, columns, PK/FK/checks | Yes | Yes | Yes | Yes | Includes PostgreSQL-specific table and column attributes |
| Indexes | Yes | Yes | Yes | Yes | Includes predicates, expressions, opclasses, `INCLUDE`, BRIN options, and `NULLS NOT DISTINCT` |
| Enums and comments | Yes | Yes | Yes | Yes | Enum value changes follow PostgreSQL restrictions |
| Domains | Yes | Yes | Yes | Yes | Unsafe base-type changes are rejected |
| Ordinary views | Yes | Yes | Yes | Yes | Options and dependency ordering are preserved |
| Materialized views | Yes | Yes | Yes | Yes | Columns, indexes, physical options, population state, and dependencies are preserved |
| Ordinary functions | Yes | Yes | Yes | Yes | Procedures and aggregates are not ordinary functions here |
| Standalone sequences | Yes | Yes | Yes | Yes | Table-owned serial/identity sequences are not duplicated |
| Table triggers | Yes | Yes | Yes | Yes | Includes comments and enabled mode |
| `NOT VALID` FK/check constraints | Yes | Yes | Yes | Yes | Validation is planned without rebuilding the constraint |
| Stored generated columns | Yes | Yes | Yes | Yes | Existing PostgreSQL behavior |
| Virtual generated columns | Yes | Yes | Yes | Yes | PostgreSQL 18 and later only |

## PostgreSQL version compatibility

The driver rejects PostgreSQL versions older than 10 when opened. Features introduced later are either selected through version-specific catalog queries or rejected before invalid SQL is planned.

| Feature | Minimum PostgreSQL version | Driver behavior |
| --- | ---: | --- |
| Base driver | 10 | Versions below 10 are rejected |
| Trigger `EXECUTE FUNCTION` spelling | 11 | PostgreSQL 10 plans `EXECUTE PROCEDURE` |
| Index `INCLUDE` | 11 | Rejected on PostgreSQL 10 |
| Materialized-view `USING` access method | 12 | Omitted during inspection/planning on older versions |
| `pg_proc.prokind` function classification | 11 | PostgreSQL 10 uses `proisagg` and `proiswindow` |
| SQL-standard function body catalog field | 14 | Inspection detects and rejects bodies the model cannot reproduce |
| View `security_invoker` | 15 | Rejected on older versions |
| Index `NULLS NOT DISTINCT` | 15 | Rejected on older versions |
| Virtual generated columns | 18 | Rejected on older versions; inspected separately on 18+ |

Version gates belong next to the catalog or SQL behavior they protect. A new PostgreSQL feature should not be implemented as an unconditional query or clause with the expectation that callers will choose a compatible server.

## Tables, constraints, columns, and indexes

The mature table path remains the foundation for the newer schema objects. Recent hardening closes several places where PostgreSQL-specific state previously disappeared.

### `NOT VALID` constraints

Foreign keys and check constraints preserve `NOT VALID` through inspection, the schema model, HCL, diffing, and migration planning. The following HCL samples are focused excerpts; referenced resources are omitted when they are not relevant to the behavior being illustrated.

```hcl
table "orders" {
  schema = schema.public

  column "customer_id" {
    type = int
  }

  foreign_key "orders_customer_fk" {
    columns     = [column.customer_id]
    ref_columns = [table.customers.column.id]
    not_valid   = true
  }

  check "positive_customer" {
    expr      = "customer_id > 0"
    not_valid = true
  }
}
```

The transition rules are:

| Current | Desired | Planned behavior |
| --- | --- | --- |
| Missing | `NOT VALID` | `ADD CONSTRAINT ... NOT VALID` |
| `NOT VALID` | Valid | `VALIDATE CONSTRAINT` |
| Valid | `NOT VALID` | Drop and recreate with `NOT VALID` |

Validation is intentionally irreversible in a migration plan: PostgreSQL has no operation that turns a validated constraint back into an unvalidated one.

Table-level checks that reference no specific column remain attached to the table. Inspection does not require a non-empty constrained-column list.

### Generated columns

Generated expressions use `schema.GeneratedExpr.Type` to distinguish `STORED` and `VIRTUAL`.

```hcl
column "total" {
  type = int
  as {
    expr = "price * quantity"
    type = VIRTUAL
  }
}
```

`VIRTUAL` requires PostgreSQL 18. Planning it against an older connected server returns a descriptive error. Generated-expression or generated-kind changes follow the existing conservative column-change rules; callers should expect drop/add when PostgreSQL cannot alter the property safely.

### Index details

The driver preserves PostgreSQL index state including:

- access method and operator classes;
- expressions, sort direction, and non-default null ordering;
- partial-index predicates;
- included non-key columns;
- `NULLS NOT DISTINCT`;
- BRIN `pages_per_range` and `autosummarize` storage parameters;
- comments and constraint-backed index identity.

In HCL, BRIN automatic summarization is represented as `auto_summarize = true`. PostgreSQL's catalog spelling remains an implementation detail.

## Ordinary views

Ordinary views use `schema.View`. Inspection captures the canonical definition, columns, comments, and dependencies. PostgreSQL-native options are represented by `ViewOptions`:

```hcl
view "active_users" {
  schema            = schema.public
  as                = "SELECT id FROM users WHERE active"
  security_barrier  = true
  security_invoker  = true
  check_option      = "local"
  comment           = "active accounts"
  depends_on        = [table.users]

  column "id" {
    type = int
  }
}
```

Body comparison uses `sqlx.BodyDefChanged` and trims PostgreSQL's harmless view-definition suffixes. Column compatibility determines whether `CREATE OR REPLACE VIEW` is safe. When a change requires destructive replacement, the planner expands it into visible drop and add changes before dependency sorting.

Generic diffing does not infer view renames. A name change is conservatively treated as drop and add unless a caller supplies `schema.RenameView` explicitly.

## Materialized views

Materialized views are PostgreSQL-specific schema objects because, unlike ordinary views, they own indexes.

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

Inspection reads materialized-view columns from `pg_attribute`, not `information_schema.columns`, because PostgreSQL does not expose materialized views there. Column comparison uses parsed type and nullability rather than raw catalog spelling.

The physical and population options are grouped in `MaterializedViewOptions`:

- `Unpopulated`, corresponding to `WITH NO DATA`;
- `AccessMethod`, corresponding to `USING` on PostgreSQL 12+;
- `Tablespace`;
- `StorageParams`, corresponding to `WITH (...)`.

```hcl
materialized_view "active_users_mv" {
  schema         = schema.public
  as             = "SELECT id FROM users WHERE active"
  unpopulated    = true
  access_method  = "heap"
  tablespace     = "fastspace"
  storage_params = ["fillfactor=80"]
  comment        = "refreshable active-user snapshot"
  depends_on     = [table.users]

  column "id" {
    type = int
  }

  index "active_users_mv_id_idx" {
    columns = [column.id]
  }
}
```

An omitted access method compares equal to the connected server's `default_table_access_method`. This prevents a materialized view inspected with an explicit catalog access method from drifting against equivalent HCL that relies on the server default.

Index-only changes use index DDL. Definition, column, or physical-option changes require drop and recreate because PostgreSQL has no `CREATE OR REPLACE MATERIALIZED VIEW`. Replacement is expanded before sorting so dependents are removed first and restored afterward.

The driver models whether the view is populated at creation, but it does not model ongoing refresh policy. It will not guess whether an application wants `REFRESH`, `CONCURRENTLY`, scheduled refresh, or manual orchestration.

## Functions

Ordinary PostgreSQL functions are schema objects identified by schema, name, and identity argument string. The raw `args` representation is intentional: it matches the syntax needed by both `CREATE FUNCTION` and `DROP FUNCTION` without introducing a partial PostgreSQL argument parser.

```hcl
function "add_one" {
  schema           = schema.public
  args             = "n integer"
  returns          = "integer"
  language         = "sql"
  as               = "SELECT n + 1"
  volatility       = "immutable"
  strict           = true
  security_definer = false
  cost             = 500
  parallel         = "safe"
  comment          = "adds one"

  set "search_path" {
    value = "public"
  }
}
```

Inspection and round-trip conversion preserve:

- arguments and return type;
- language and body;
- volatility;
- strict and security-definer flags;
- non-default cost and rows estimates;
- non-default parallel safety;
- local `SET` clauses;
- comments and catalog dependencies.

PostgreSQL defaults are normalized away: cost `100` for most languages (`1` for C/internal), rows `1000` for set-returning functions, and parallel `UNSAFE`. This keeps inspected HCL stable and avoids false changes.

Only `pg_proc.prokind = 'f'` is managed on PostgreSQL 11+. PostgreSQL 10 uses equivalent legacy catalog flags. Procedures, aggregates, and window-function internals are excluded.

PostgreSQL 14 introduced SQL-standard function bodies stored in `prosqlbody`. The current `Function` model emits quoted `AS` bodies and cannot faithfully reproduce that representation. Inspection therefore returns an explicit unsupported error instead of silently rewriting the function.

Most modifications use `CREATE OR REPLACE FUNCTION`. A return-type change requires drop and create and is expanded before dependency sorting so dependent objects are handled in the correct order.

## Standalone sequences

Standalone sequences use the PostgreSQL `Sequence` object. Inspection includes only `pg_class.relkind = 'S'` sequences that are neither extension-owned nor owned by serial/identity columns.

```hcl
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

Diffing is default-aware for type, start, increment, cache, bounds, and cycle. The current runtime value (`last_value`) is operational data, not desired schema state, and is not migrated.

## Domains and user-defined types

Domains preserve schema, base type, nullability, default expression, check constraints, collation, comments, and dependencies on object-backed types.

```hcl
domain "email" {
  schema  = schema.public
  type    = text
  null    = false
  default = "'unknown'"
  collate = "C"
  comment = "validated email address"

  check "email_format" {
    expr = "VALUE LIKE '%@%'"
  }
}
```

Domain default, nullability, checks, and comments can be altered. A base-type change is detected but rejected during planning because silently dropping and recreating a domain can break columns, functions, and other dependents. PostgreSQL also does not support altering a domain collation in place.

Qualified enum, domain, and composite types—and arrays of those types—are resolved semantically. Array resolution uses the element type returned by PostgreSQL rather than leaving a typed nil object inside `ArrayType`; this is important for schemas that use qualified enum or domain arrays.

Enums are fully managed, including comments. Composite types can be resolved as column/function dependency types, but standalone composite-resource lifecycle support is not complete and must not be advertised as managed.

## Triggers

Triggers remain table-owned in the schema model (`Table.Triggers`) and are top-level HCL resources for readability and cross-resource references.

```hcl
trigger "audit_insert" {
  on      = table.users
  timing  = "after"
  events  = ["insert"]
  each    = "row"
  execute = function.audit_user
  args    = ["users"]
  when    = "NEW.id IS NOT NULL"
  enabled = "replica"
  comment = "audit inserts"
}
```

Inspection captures timing, events, row/statement scope, function, arguments, `WHEN`, canonical definition, comments, and non-default enabled mode. Supported HCL enabled values are `origin`/`enabled`, `replica`, `always`, and `disabled`; default origin mode is normally omitted.

PostgreSQL does not support `CREATE OR REPLACE TRIGGER`, so modifications are planned as drop and create. Enabled-mode-only changes use `ALTER TABLE ... ENABLE/DISABLE TRIGGER` and preserve a reverse statement. PostgreSQL 10 receives the legacy `EXECUTE PROCEDURE` syntax; PostgreSQL 11+ receives `EXECUTE FUNCTION`.

Trigger rename inference is not automatic. Explicit `schema.RenameTrigger` changes are supported.

## Dependency ordering and destructive replacements

Dependencies come from two sources:

- PostgreSQL catalogs during inspection (`pg_depend`, `pg_rewrite`, and direct trigger relations);
- explicit HCL `depends_on` references where the database cannot expose the relationship reliably.

The generic change sorter can only order operations it can see. For that reason, destructive modifications are expanded before sorting:

```text
Modify function return type       -> DropFunction + AddFunction
Modify materialized view body     -> DropMaterializedView + AddMaterializedView
Incompatible ordinary-view change -> DropView + AddView
```

This allows dependent triggers, views, materialized views, and functions to be dropped before their dependency and recreated after it. Hiding replacement SQL inside a single modify operation would defeat dependency ordering.

Catalog dependencies are linked only when both ends exist in the inspected realm and the relevant inspect mode was requested. System objects, extension internals, excluded schemas, and unsupported object types are intentionally not inserted as dangling managed references.

PostgreSQL does not expose every runtime dependency. Dynamic SQL and dependencies constructed inside procedural bodies may require explicit `depends_on` declarations.

## Diff and normalization rules

PostgreSQL often stores an explicit value even when HCL relies on a server default. Equality functions normalize these differences before reporting drift. Current examples include:

- materialized-view access method versus `default_table_access_method`;
- sequence defaults;
- function cost, rows, and parallel safety;
- schema-qualified versus equivalent local user-defined types;
- harmless formatting differences in view and function bodies;
- parsed materialized-view column types versus raw catalog spelling.

Normalization must be semantic and narrowly scoped. It must not erase distinctions that affect PostgreSQL behavior, such as `NOT VALID`, trigger enabled state, view security options, materialized-view population state, or BRIN storage parameters.

## Migration reversibility

Planner output includes reverse SQL when the previous state can be reconstructed safely. Examples include comments, trigger state, ordinary object creation, and most option changes.

Some operations are intentionally irreversible or only partially reversible:

- validating a constraint cannot be undone as an inverse validation operation;
- dropping data-bearing tables, columns, sequences, or materialized views cannot restore runtime data;
- destructive object replacement can restore the previous definition but not necessarily runtime state or concurrent activity;
- schema drops use `CASCADE`, so external or uninspected dependents may be affected.

Callers should treat a syntactically present reverse statement as a schema reversal, not a transactional guarantee about data, locks, permissions, or side effects.

## Explicit limitations

The driver intentionally fails or stays conservative where it cannot preserve semantics. Current limitations include:

- PostgreSQL procedures and aggregates are not managed as functions.
- SQL-standard function bodies on PostgreSQL 14+ are detected but not representable.
- Function options such as `LEAKPROOF`, `SUPPORT`, and `TRANSFORM` are not modeled.
- Constraint triggers, transition tables, `UPDATE OF` column lists, and deferrability options are not modeled.
- Materialized-view refresh execution and refresh policy are not schema state.
- Ownership, grants, and privileges are not modeled for the objects described here.
- Standalone composite-type lifecycle management is incomplete.
- Automatic rename inference is intentionally absent for most objects.
- Unsafe domain base-type rewrites are rejected.
- Dynamic SQL dependencies cannot always be inferred.
- Aggregates, policies, extensions, and event triggers in HCL are explicitly rejected by this package rather than silently ignored.

When extending support, prefer a clear unsupported error over accepting syntax that will be dropped during inspection, marshaling, diffing, or migration.

## HCL round-trip contract

For every managed attribute, both directions must exist:

```text
HCL -> schema object -> migration SQL
database -> inspection -> schema object -> HCL
```

References must resolve to the actual object in the realm, including schema-qualified references and arrays of user-defined types. Defaults should be omitted only when omission is semantically equivalent on the connected PostgreSQL version.

An HCL round-trip test should verify more than successful parsing. It should assert that:

1. the decoded object has the expected concrete type and attributes;
2. marshaling emits the attribute again;
3. re-evaluation preserves references and object identity;
4. diffing the two semantic states is empty.

## Verification status

The current implementation has two complementary layers of verification: in-process package checks and live PostgreSQL round trips.

### Package-level checks

The PostgreSQL unit suite covers catalog query selection, scan behavior, schema conversion, diff classification, SQL planning, reverse SQL, and HCL round trips.

```sh
go test ./sql/postgres
go test -race ./sql/postgres
go vet ./sql/postgres
```

Related schema and SQL utility packages are also exercised because the PostgreSQL driver relies on their generic inspection modes, dependency sorter, and diff machinery.

```sh
go test ./sql/schema ./sql/internal/sqlx ./sql/internal/specutil ./sql/postgres
go test ./sql/...
```

### Live PostgreSQL matrix

Live Docker-backed verification has been run against PostgreSQL 10 through 18.

| Coverage | Verified versions |
| --- | --- |
| Driver open and compatibility paths | 10–18 |
| `NOT VALID` constraint lifecycle | 10–18 |
| Function create/inspect round trip | 10–18 |
| Core integration suite | 16, 17, 18 |
| Materialized-view round trip | 10, 12, 15, 18 |
| Trigger round trip | 10, 12, 15, 18 |
| Virtual generated columns | 18 |

The integration compose configuration includes PostgreSQL 16, 17, and 18 services in addition to the older-version coverage. Focused round-trip tests live in `internal/integration/postgres_test.go`:

- `TestPostgres_NotValidConstraints`
- `TestPostgres_VirtualGeneratedColumn`
- `TestPostgres_FunctionRoundTrip`
- `TestPostgres_MaterializedViewRoundTrip`
- `TestPostgres_TriggerRoundTrip`

Live tests are the strongest evidence for catalog compatibility, but they do not prove every production condition. Permissions, large catalogs, lock contention, concurrent DDL, unusual extensions, locale/collation combinations, and failure during multi-statement plans still require scenario-specific validation.

## Maintainer checklist

Before changing or adding a PostgreSQL feature, answer these questions in order:

1. Which PostgreSQL versions expose the catalog fields and accept the SQL?
2. Is there already a model, attribute, query helper, or analogous object pattern in this package?
3. Can inspection distinguish an omitted default from meaningful state?
4. Can HCL express and reproduce the state without loss?
5. Does diffing compare semantics rather than formatting?
6. Is the change in-place, or must it become drop and add before dependency sorting?
7. What is the reverse SQL, and is it genuinely reversible?
8. What happens to dependents, comments, enabled/populated state, and physical options?
9. Does an unsupported case fail explicitly rather than disappear silently?
10. Is there a unit test, HCL round trip, planner assertion, and live version test where practical?

The safest implementation pattern is to follow an established lifecycle end to end. Local one-off fixes in only the inspector, codec, differ, or planner usually create drift elsewhere.

## Confidence boundary

The driver now has strong evidence for the implemented PostgreSQL 10–18 catalog and DDL paths described above. Confidence is highest for deterministic schema round trips covered by unit and live tests, and lower for operational behavior that depends on production permissions, workload, locks, external dependents, or extension-defined objects.

This document should be updated in the same change whenever support, a version gate, an HCL contract, or a known limitation changes.
