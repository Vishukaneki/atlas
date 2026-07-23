# Amazon Redshift Driver

This directory contains the Amazon Redshift driver for Atlas. The driver is
being implemented as a Redshift dialect, not as a PostgreSQL compatibility
mode. Redshift shares PostgreSQL's wire protocol and some syntax, but its
catalogs, constraints, table design attributes, supported types, and DDL
semantics are different.

The driver's round-trip contract is:

```text
Redshift catalogs
    -> Atlas schema model
    -> Redshift HCL
    -> semantic diff
    -> Redshift migration plan
    -> Redshift catalogs
```

A feature is complete only when the state that affects its behavior survives
this complete loop. Unsupported state should return a descriptive error rather
than being silently ignored.

## Current status

The package-level driver, inspection, diff, migration, and HCL foundations are
implemented. The driver is still under development and does not yet provide the
same lifecycle breadth as the PostgreSQL driver.

| Capability | Inspect | HCL | Diff | Plan | Status |
| --- | --- | --- | --- | --- | --- |
| Schemas and schema comments | Yes | Yes | Yes | Yes | Implemented |
| Tables and table comments | Yes | Yes | Yes | Yes | Implemented |
| Columns, nullability, defaults, and comments | Yes | Yes | Yes | Partial | Creation, comments, and safe `VARCHAR` widening are supported |
| Redshift scalar and warehouse-native types | Yes | Yes | Yes | Yes | Implemented for the types listed below |
| Distribution style and distribution key | Yes | Yes | Yes | Yes | Creation and supported table-level alterations are implemented |
| Compound and interleaved sort keys | Yes | Yes | Yes | Partial | Compound/AUTO alteration is supported; ALTER cannot create an interleaved key |
| Automatic distribution behavior | Yes | Yes | Yes | Yes | Managed AUTO(KEY) physical keys are normalized away |
| Automatic sort behavior | Partial | Yes | Partial | Yes | Catalog identification of an AUTO-managed physical sort key remains incomplete |
| Column compression encoding | Yes | Yes | Yes | Partial | Explicit encoding changes are supported; resetting table-wide AUTO is pending |
| Identity columns | Yes | Yes | Yes | Partial | Creation is supported; adding or altering identity is rejected |
| Primary keys | Yes | Yes | Yes | Yes | Modeled as informational Redshift constraints |
| Unique constraints | Yes | Yes | Yes | Yes | Modeled as constraints, not secondary indexes |
| Foreign keys | Yes | Yes | Yes | Yes | Referential actions are rejected because Redshift does not support them |
| Ordinary views | Yes | Yes | Yes | Yes | Definitions, columns, comments, dependencies, rename, and replacement are implemented |
| Late-binding views | Yes | Yes | Yes | Yes | `WITH NO SCHEMA BINDING` is preserved; catalog dependencies are intentionally absent |
| Materialized views | Yes | Yes | Yes | Yes | Definitions, comments, columns, table design, AUTO REFRESH, dependencies, and safe replacement are implemented |
| External schemas and Spectrum tables | No | No | No | No | Not yet designed |
| CLI `redshift://` availability | Yes | N/A | N/A | N/A | Registered in the package and imported by the Atlas CLI |

`Partial` means the model can represent and compare the feature, but at least
one valid transition cannot yet be planned safely.

## Implemented architecture

| Area | Files | Responsibility |
| --- | --- | --- |
| Connection and registration | `driver.go` | URL parsing, Redshift server verification, Atlas driver registration, clean checks, statement scanning |
| Catalog inspection | `inspect.go` | Schemas, tables, views, columns, dependencies, physical table attributes, identities, defaults, and comments |
| Type conversion | `convert.go` | Redshift catalog type parsing and SQL type formatting |
| Semantic diff | `diff.go` | Redshift-aware comparison and server-default normalization |
| Migration planning | `migrate.go` | Redshift DDL generation, validation, ordering, and reversibility metadata |
| HCL and SQLSpec | `sqlspec.go` | Redshift HCL decoding, encoding, type registry, references, and validation |
| Package tests | `redshift_test.go`, `sqlspec_test.go` | Catalog scanning, conversion, diff, planning, HCL, and rejection behavior |
| Live test | `internal/integration/redshift_test.go` | Environment-gated inspect/apply/reinspect round trip |

The driver reuses Atlas infrastructure such as `sqlx.Diff`, dependency sorting,
SQL builders, SQLSpec conversion, and schema reference linking. Redshift-specific
catalog queries and attributes remain in this package.

## Connection behavior

The registered driver name is `redshift`. A client URL has the following form:

```text
redshift://user:password@host:5439/database?sslmode=require&search_path=analytics
```

The opener uses the PostgreSQL wire driver after converting the URL to a
PostgreSQL DSN. During `Open`, it queries the server version and rejects a
PostgreSQL server whose version string does not identify Amazon Redshift.
Wire-protocol compatibility is therefore not treated as dialect identity.

The package registers its opener, URL parser, and HCL codec with `sqlclient`.
The Atlas CLI blank-imports `sql/redshift`, making the `redshift://` scheme
available in the compiled CLI binary. A CLI-package regression test verifies
the registration without requiring a network connection.

## Inspection

Inspection currently supports `schema.InspectSchemas`, `schema.InspectTables`,
and `schema.InspectViews`. Other inspection modes are rejected.

The inspection pipeline reads:

1. User schemas and comments from `pg_namespace`.
2. ordinary Redshift tables, comments, and distribution style from
   `pg_class_info`;
3. columns, types, defaults, nullability, encoding, distribution-key state,
   sort-key position, and comments from `svv_redshift_columns`;
4. primary and unique constraints from `information_schema`;
5. foreign keys through `SHOW CONSTRAINTS FOREIGN KEYS`;
6. relation kind and comments from `SHOW TABLES`, including ordinary,
   late-binding, and materialized views;
7. view definitions through `SHOW VIEW`;
8. standard-view columns through `pg_get_cols`;
9. late-binding identity and columns through
   `pg_get_late_binding_view_cols`;
10. materialized-view AUTO REFRESH state from `svv_mv_info`, distribution
    state from `pg_class_info`, and result columns from
    `svv_redshift_columns`;
11. table and standard-view dependencies through Redshift's
    PostgreSQL-compatible rewrite catalogs, and nested materialized-view
    dependencies through `svv_mv_dependency`;
12. cross-object references through Atlas schema linking.

The inspector handles compound sort-key order and uses negative catalog
positions to identify interleaved sort keys. Identity defaults are parsed into
an `Identity` attribute containing generation mode, seed, and step.

When automatic distribution currently selects a physical key, Redshift exposes
that column as a distkey. If the table's declared distribution style is `AUTO`,
the inspector does not turn this managed physical choice into a declared
`DistributionKey`.

System schemas are excluded. Schema and table filters use query parameters, and
identifiers used by `SHOW CONSTRAINTS` are quoted component by component.

`SHOW VIEW` returns a SELECT body for a standard view but can return complete
`CREATE VIEW ... WITH NO SCHEMA BINDING` DDL for a late-binding view. The
inspector deliberately normalizes both forms to the body stored in
`schema.View.Def`. Late-binding views never receive inferred dependencies:
Redshift resolves their references at query time and does not record a schema
dependency.

Materialized views use a Redshift-specific schema object because their table
design and refresh behavior do not fit the generic view model. Inspection
requires a matching `svv_mv_info` row for every materialized view discovered
by `SHOW TABLES`. Redshift restricts this catalog to materialized views owned
by the current user; the driver returns an error instead of guessing
`AUTO REFRESH NO` when the row is hidden.

## Redshift schema attributes

The package defines the following Redshift-specific Atlas attributes:

| Attribute | Attached to | Meaning |
| --- | --- | --- |
| `DistributionStyle` | table | `AUTO`, `EVEN`, `KEY`, or `ALL` |
| `DistributionKey` | column | Marks the single column used by `DISTSTYLE KEY` |
| `SortKey` | table | `AUTO`, `COMPOUND`, or `INTERLEAVED`, with ordered columns |
| `Encoding` | column | Explicit Redshift compression encoding |
| `Identity` | column | `ALWAYS` or `BY DEFAULT` identity with seed and step |
| `NoSchemaBinding` | view | Marks a Redshift late-binding view |
| `MaterializedViewOptions` | materialized view | Whether Redshift maintains the view with `AUTO REFRESH` |

Validation enforces relationships between these attributes. For example,
`DISTSTYLE KEY` requires exactly one `DISTKEY` column, other distribution
styles reject a distribution key, automatic sort keys reject explicit columns,
and interleaved sort keys accept no more than eight columns.

## Supported types

The type parser accepts Redshift aliases and normalizes them to canonical SQL.
The HCL registry currently covers:

- `boolean`;
- `smallint`, `integer`, and `bigint`;
- `real` and `double precision`;
- `decimal(precision, scale)`;
- `character(size)` and `character varying(size)`;
- `date`;
- `time without time zone` and `time with time zone`;
- `timestamp without time zone` and `timestamp with time zone`;
- `varbyte(size)`;
- `geometry` and `geography`;
- `super`;
- `hllsketch`;
- `interval year to month` and `interval day to second`.

Unsupported PostgreSQL types are not accepted merely because the wire protocol
is PostgreSQL-compatible.

An omitted `character` width is normalized to one byte, and an omitted
`character varying` width is normalized to 256 bytes, matching Redshift table
semantics. Their maximum supported widths are 4,096 and 65,535 bytes,
respectively.

## Redshift HCL

The Redshift codec supports schema and table comments, column defaults,
constraints, and the warehouse-specific attributes described above.

```hcl
schema "analytics" {
  comment = "warehouse schema"
}

table "accounts" {
  schema = schema.analytics

  column "id" {
    type = bigint
    identity {
      generated = ALWAYS
    }
  }

  primary_key "accounts_pkey" {
    columns = [column.id]
  }

  dist_style = EVEN
}

table "events" {
  schema = schema.analytics

  column "id" {
    type = bigint
    identity {
      generated = BY_DEFAULT
      seed      = 100
      step      = 10
    }
  }

  column "account_id" {
    type     = bigint
    encode   = AZ64
    dist_key = true
  }

  column "created_at" {
    type    = timestamp
    default = sql("getdate()")
    encode  = AZ64
  }

  primary_key "events_pkey" {
    columns = [column.id]
  }

  foreign_key "events_account_id_fkey" {
    columns     = [column.account_id]
    ref_columns = [table.accounts.column.id]
  }

  dist_style = KEY

  sort_key {
    type    = COMPOUND
    columns = [column.created_at, column.account_id]
  }
}
```

Secondary-index blocks and check constraints are rejected. Redshift unique
constraints use a dedicated `unique` block so they are not confused with
physical secondary indexes:

```hcl
unique "accounts_email_key" {
  columns = [column.email]
}
```

Ordinary and late-binding views use Atlas's standard `view` block. Explicit
`depends_on` references are preserved for migration ordering. The
`no_schema_binding` attribute maps directly to Redshift's late-binding clause:

```hcl
view "events_v" {
  schema     = schema.analytics
  as         = "SELECT id FROM analytics.events"
  depends_on = [table.events]
  comment    = "bound events"
}

view "external_events_v" {
  schema            = schema.analytics
  as                = "SELECT id FROM spectrum.events"
  no_schema_binding = true
}
```

Materialized views use a dedicated block. Result columns are discovered state,
not user-authored blocks: Redshift derives them from the `AS` query. Layout
attributes name those result columns when a distribution or sort key is
requested.

```hcl
materialized_view "events_mv" {
  schema       = schema.analytics
  as           = "SELECT id, created_at FROM analytics.events"
  auto_refresh = true
  dist_style   = "KEY"
  dist_key     = "id"
  sort_key     = ["created_at", "id"]
  depends_on   = [table.events]
  comment      = "event projection"
}
```

The supported layouts are `AUTO`, `EVEN` (the omitted creation default), `KEY`,
and `ALL`, with compound sort keys. Because Redshift exposes AUTO for
materialized views only through `ALTER`, the planner creates the view as EVEN
and then applies `ALTER DISTSTYLE AUTO`. `AUTO REFRESH` is rejected for a
materialized view that depends on another materialized view because Redshift
does not support that combination. `BACKUP NO` is deliberately not exposed yet:
Redshift documents the DDL option but does not expose a documented inspection
source that would allow it to survive a round trip.

The codec validates both directions. Invalid HCL is rejected while decoding,
and unsupported Atlas objects or attributes are rejected while marshaling.

## Diff and normalization

The diff implementation compares canonical Redshift types and detects changes
to:

- schema, table, and column comments;
- column type, nullability, and default;
- explicit column encoding;
- distribution key;
- identity generation, seed, and step;
- table distribution style;
- sort-key type, order, and columns;
- primary, unique, and foreign-key constraints;
- ordinary-view definitions and comments;
- late-binding versus schema-bound view behavior.
- materialized-view definitions, comments, AUTO REFRESH state, distribution,
  distribution key, and compound sort key.

Omitted desired encoding represents Redshift-managed encoding. An inspected
physical encoding selected by Redshift is therefore ignored when the desired
column does not request an explicit encoding. This prevents automatic table
optimization from producing perpetual schema drift.

Normalization must remain narrow. It must not erase an explicit requested
encoding, distribution strategy, sort-key definition, identity property, or
constraint.

HCL source positions are ignored when comparing view attributes. On a
development Redshift target, `NormalizeSchema` and `NormalizeRealm` use
create-and-reinspect normalization so Redshift-canonicalized view definitions
do not cause textual drift.

## Migration planning

Implemented planning includes:

- create, drop, and comment on schemas;
- create, drop, and rename tables;
- create tables with Redshift distribution, sort, encoding, identity, and
  informational constraints;
- add, drop, and rename columns, subject to Redshift restrictions;
- add and drop named primary, unique, and foreign-key constraints;
- alter distribution style and distribution key as one table-level operation;
- alter compound and automatic sort keys;
- alter explicit column compression encoding;
- increase the width of unconstrained `VARCHAR` columns that have no default
  or incompatible encoding;
- add, modify, and remove schema, table, and column comments;
- create, drop, rename, comment on, and replace standard and late-binding
  views;
- create, drop, comment on, and alter supported materialized-view table design
  and AUTO REFRESH options;
- replace materialized-view definitions with dependency-aware drop/create
  ordering that includes unchanged transitive materialized and ordinary-view
  dependents;
- reverse statements where the original state is sufficient to construct one.

Redshift permits `CREATE OR REPLACE VIEW` only when the output has exactly the
same number of columns with the same names, order, and types. The planner uses
replacement only when inspected column metadata proves that invariant.
Otherwise, or when changing schema-binding mode, it expands the modification
to explicit `DROP VIEW` and `CREATE VIEW` changes before dependency sorting.
The expansion includes unchanged transitive standard-view dependents, ensuring
they are dropped first and recreated last instead of blocking Redshift's
default `RESTRICT` behavior. It is intentionally conservative when target
column metadata is unavailable.

The planner intentionally rejects operations it cannot yet express safely:

- column type changes other than safe `VARCHAR` widening;
- `VARCHAR` shrinking, constrained columns, columns with defaults, and
  encodings Redshift prohibits from width alteration;
- column nullability, default, and identity changes;
- adding identity columns with `ALTER TABLE ADD COLUMN`;
- creating an interleaved sort key through `ALTER TABLE`;
- altering distribution or encoding while the target remains interleaved;
- resetting encoding to automatic management until table-level `ENCODE AUTO`
  intent is represented;
- changes to unique constraints that require replacement;
- foreign-key referential actions;
- secondary indexes and check constraints;
- unsupported schema objects and attributes.

These errors are preferable to generating PostgreSQL SQL that is invalid or
semantically different on Redshift.

Redshift does not allow `ALTER COLUMN ... TYPE VARCHAR(...)` inside a
transaction block. A plan containing this operation is therefore marked
non-transactional. Widening is not marked reversible because data written
afterward may not fit the previous width.

## Verification

Package-level verification:

```shell
go test -count=1 ./sql/redshift
go test -race ./sql/redshift
go vet ./sql/redshift
go test ./sql/...
```

The live integration test is opt-in because Redshift is not provided by the
local Docker integration matrix:

```shell
cd internal/integration
REDSHIFT_URL='redshift://user:pass@host:5439/database?sslmode=require' \
  go test -run='^TestRedshift_RoundTrip$' -count=1
```

The test creates a unique disposable schema, creates two related tables,
reinspects them, checks for an empty diff, exercises physical table
alterations and `VARCHAR` widening, exercises unique-constraint drop/add,
creates, inspects, and replaces standard and late-binding views, and exercises
the materialized-view lifecycle before removing the schema with `CASCADE`.

Set `REDSHIFT_RESTRICTED_URL` to run the same inspection through a second user.
The live test skips when `REDSHIFT_URL` is not configured. A skipped live test
proves compilation of the harness, not compatibility with a real cluster.

## Roadmap

Work should proceed in lifecycle-sized increments:

1. **Automatic table state**: find a metadata source that distinguishes
   table-level `ENCODE AUTO`, `SORTKEY AUTO`, and `SORTKEY NONE` for empty
   tables and restricted users. Do not infer declaration intent from physical
   encodings or sort columns.
2. **View metadata hardening**: verify catalog visibility, `SHOW VIEW` output,
   and dependency inspection with restricted users on provisioned and
   Serverless Redshift.
3. **Materialized-view metadata hardening**: verify `COMMENT ON VIEW`,
   dependency catalogs, and `svv_mv_info` visibility on provisioned and
   Serverless clusters; add `BACKUP` only when an inspectable source of truth
   is available.
4. **Live coverage expansion**: exercise CLI inspect/apply, empty tables,
   automatic table optimization, restricted metadata access, and both
   provisioned and Serverless Redshift environments.
5. **External objects**: design Spectrum external schemas and tables only
   after their ownership, catalog visibility, and migration boundaries are
   understood.

Features should not be copied from PostgreSQL unless Redshift exposes
equivalent catalog state and DDL semantics.

## Maintainer checklist

Before adding or changing a feature, answer these questions:

1. Which Redshift catalog or command is the source of truth?
2. Does the query work for empty tables and restricted metadata users?
3. Is the object a Redshift table, external object, view, or materialized view?
4. Which state belongs in the generic Atlas model and which requires a
   Redshift-specific attribute or object?
5. Does HCL preserve every behaviorally relevant field?
6. Does diff normalize only Redshift-managed defaults?
7. Can Redshift alter the feature in place, or is replacement required?
8. What dependencies and locks does the operation introduce?
9. Is the reverse SQL truthful and safe?
10. Does a unit test and, where practical, a live round trip prove the complete
    lifecycle?

The smallest durable implementation is the one that completes a real
round-trip boundary without pretending unsupported behavior exists.
