// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package integration

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/redshift"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlclient"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestRedshift_RoundTrip(t *testing.T) {
	raw := os.Getenv("REDSHIFT_URL")
	if raw == "" {
		t.Skip("REDSHIFT_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := openRedshift(t, ctx, raw)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	name := fmt.Sprintf("atlas_redshift_%d_%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := client.ExecContext(cctx, "DROP SCHEMA IF EXISTS "+quoteIdent(name)+" CASCADE")
		require.NoError(t, err)
	})

	desired := redshiftRealm(name)
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.AddSchema{S: desired.Schemas[0]},
		&schema.AddTable{T: desired.Schemas[0].Tables[0]},
		&schema.AddTable{T: desired.Schemas[0].Tables[1]},
	}))
	assertRedshiftSynced(t, ctx, client.Driver, desired.Schemas[0])

	events := desired.Schemas[0].Tables[1]
	eventID, accountRef, createdAt := events.Columns[0], events.Columns[1], events.Columns[2]
	accountRef.Attrs = schema.RemoveAttr[*redshift.DistributionKey](accountRef.Attrs)
	eventID.AddAttrs(&redshift.DistributionKey{})
	schema.ReplaceOrAppend(&accountRef.Attrs, &redshift.Encoding{Type: "ZSTD"})
	events.Columns[3].SetType(&schema.StringType{T: "varchar", Size: 2048})
	schema.ReplaceOrAppend(&events.Attrs, &redshift.SortKey{
		Type:    "COMPOUND",
		Columns: []*schema.Column{accountRef, createdAt},
	})
	current, err := client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	changes, err := client.Driver.SchemaDiff(current, desired.Schemas[0])
	require.NoError(t, err)
	require.NoError(t, client.Driver.ApplyChanges(ctx, changes))
	assertRedshiftSynced(t, ctx, client.Driver, desired.Schemas[0])

	accounts := desired.Schemas[0].Tables[0]
	unique := accounts.Indexes[0]
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.ModifyTable{T: accounts, Changes: []schema.Change{&schema.DropIndex{I: unique}}},
	}))
	inspected, err := client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	got, ok := inspected.Table(accounts.Name)
	require.True(t, ok)
	require.Empty(t, got.Indexes)

	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.ModifyTable{T: accounts, Changes: []schema.Change{&schema.AddIndex{I: unique}}},
	}))
	assertRedshiftSynced(t, ctx, client.Driver, desired.Schemas[0])

	bound := schema.NewView("events_v",
		fmt.Sprintf("SELECT id, account_id FROM %s.events", quoteIdent(name)),
	).SetSchema(desired.Schemas[0]).AddDeps(events)
	late := schema.NewView("late_events_v",
		fmt.Sprintf("SELECT id, account_id FROM %s.events", quoteIdent(name)),
	).SetSchema(desired.Schemas[0]).AddAttrs(
		&redshift.NoSchemaBinding{},
		&schema.Comment{Text: "late-binding events"},
	)
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.AddView{V: bound},
		&schema.AddView{V: late},
	}))
	inspected, err = client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	gotBound, ok := inspected.View(bound.Name)
	require.True(t, ok)
	require.Len(t, gotBound.Columns, 2)
	require.Contains(t, gotBound.Def, "events")
	gotLate, ok := inspected.View(late.Name)
	require.True(t, ok)
	require.True(t, hasRedshiftAttr[*redshift.NoSchemaBinding](gotLate.Attrs))
	require.Equal(t, "late-binding events", integrationComment(gotLate.Attrs))
	require.Empty(t, gotLate.Deps, "late-binding views must not acquire catalog dependencies")

	replacement := schema.NewView(gotBound.Name,
		fmt.Sprintf("SELECT id, account_id FROM %s.events WHERE id > 0", quoteIdent(name)),
	).SetSchema(inspected).AddColumns(gotBound.Columns...).AddDeps(gotBound.Deps...)
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.ModifyView{From: gotBound, To: replacement},
	}))
	inspected, err = client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	gotBound, ok = inspected.View(bound.Name)
	require.True(t, ok)
	require.Contains(t, gotBound.Def, "> 0")

	if restricted := os.Getenv("REDSHIFT_RESTRICTED_URL"); restricted != "" {
		t.Run("RestrictedInspector", func(t *testing.T) {
			c := openRedshift(t, ctx, restricted)
			defer c.Close()
			got, err := c.Driver.InspectSchema(ctx, name, nil)
			require.NoError(t, err)
			_, accountsOK := got.Table("accounts")
			_, eventsOK := got.Table("events")
			require.True(t, accountsOK && eventsOK)
		})
	}

	mvID := schema.NewIntColumn("id", "bigint").AddAttrs(&redshift.DistributionKey{})
	mvAccountID := schema.NewIntColumn("account_id", "bigint")
	mv := redshift.NewMaterializedView("events_mv",
		fmt.Sprintf("SELECT id, account_id FROM %s.events", quoteIdent(name)),
	).SetSchema(desired.Schemas[0]).AddColumns(mvID, mvAccountID).AddDeps(events).AddAttrs(
		&redshift.DistributionStyle{V: "KEY"},
		&redshift.SortKey{Type: "COMPOUND", Columns: []*schema.Column{mvAccountID, mvID}},
		&schema.Comment{Text: "materialized events"},
	)
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.AddObject{O: mv},
	}))
	inspected, err = client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	gotMV := integrationMaterializedView(t, inspected, mv.Name)
	require.Equal(t, "KEY", integrationDistStyle(gotMV.Attrs))
	require.Equal(t, "id", integrationDistKey(gotMV.Columns))
	require.Equal(t, []string{"account_id", "id"}, integrationSortColumns(gotMV.Attrs))
	require.Equal(t, "materialized events", integrationComment(gotMV.Attrs))

	targetMV := redshift.NewMaterializedView(gotMV.Name, gotMV.Def).
		SetSchema(inspected).
		AddColumns(gotMV.Columns...).
		AddDeps(gotMV.Deps...).
		AddAttrs(
			&redshift.DistributionStyle{V: "ALL"},
			&redshift.MaterializedViewOptions{AutoRefresh: true},
			&schema.Comment{Text: "materialized events"},
		)
	require.NoError(t, client.Driver.ApplyChanges(ctx, []schema.Change{
		&schema.ModifyObject{From: gotMV, To: targetMV},
	}))
	inspected, err = client.Driver.InspectSchema(ctx, name, nil)
	require.NoError(t, err)
	gotMV = integrationMaterializedView(t, inspected, mv.Name)
	require.Equal(t, "ALL", integrationDistStyle(gotMV.Attrs))
	require.Empty(t, integrationSortColumns(gotMV.Attrs))
	require.True(t, integrationAutoRefresh(gotMV.Attrs))

}

func redshiftRealm(name string) *schema.Realm {
	r := schema.NewRealm(schema.New(name).AddAttrs(&schema.Comment{Text: "Atlas Redshift integration schema"}))
	s := r.Schemas[0]

	accountID := schema.NewIntColumn("id", "bigint").
		AddAttrs(&redshift.Identity{Generation: "ALWAYS", Seed: 1, Step: 1})
	email := schema.NewColumn("email").
		SetType(&schema.StringType{T: "varchar", Size: 128}).
		AddAttrs(&redshift.Encoding{Type: "ZSTD"}, &schema.Comment{Text: "account email"})
	accounts := schema.NewTable("accounts").
		SetSchema(s).
		AddColumns(accountID, email).
		SetPrimaryKey(schema.NewPrimaryKey(accountID).SetName("accounts_pkey")).
		AddIndexes(schema.NewUniqueIndex("accounts_email_key").AddColumns(email)).
		AddAttrs(
			&redshift.DistributionStyle{V: "EVEN"},
			&schema.Comment{Text: "accounts dimension"},
		)

	eventID := schema.NewIntColumn("id", "bigint").
		AddAttrs(&redshift.Identity{Generation: "BY DEFAULT", Seed: 100, Step: 10})
	accountRef := schema.NewIntColumn("account_id", "bigint").
		AddAttrs(&redshift.DistributionKey{}, &redshift.Encoding{Type: "AZ64"})
	createdAt := schema.NewTimeColumn("created_at", "timestamp without time zone").
		SetDefault(&schema.RawExpr{X: "getdate()"}).
		AddAttrs(&redshift.Encoding{Type: "AZ64"})
	payload := schema.NewColumn("payload").
		SetType(&schema.StringType{T: "varchar", Size: 1024}).
		SetNull(true)
	events := schema.NewTable("events").
		SetSchema(s).
		AddColumns(eventID, accountRef, createdAt, payload).
		SetPrimaryKey(schema.NewPrimaryKey(eventID).SetName("events_pkey")).
		AddForeignKeys(
			schema.NewForeignKey("events_account_id_fkey").
				AddColumns(accountRef).
				SetRefTable(accounts).
				AddRefColumns(accountID),
		).
		AddAttrs(
			&redshift.DistributionStyle{V: "KEY"},
			&redshift.SortKey{Type: "COMPOUND", Columns: []*schema.Column{createdAt, accountRef}},
			&schema.Comment{Text: "event facts"},
		)
	s.AddTables(accounts, events)
	return r
}

func assertRedshiftSynced(t *testing.T, ctx context.Context, drv migrate.Driver, desired *schema.Schema) {
	t.Helper()
	inspected, err := drv.InspectSchema(ctx, desired.Name, nil)
	require.NoError(t, err)
	changes, err := drv.SchemaDiff(inspected, desired)
	require.NoError(t, err)
	require.Emptyf(t, changes, "live Redshift schema drifted after round trip: %#v", changes)
}

func openRedshift(t *testing.T, ctx context.Context, raw string) *sqlclient.Client {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	switch strings.ToLower(u.Scheme) {
	case "postgres", "postgresql":
		u.Scheme = redshift.DriverName
	case redshift.DriverName:
	default:
		t.Fatalf("REDSHIFT_URL must use redshift, postgres, or postgresql scheme, got %q", u.Scheme)
	}
	c, err := sqlclient.Open(ctx, u.String())
	require.NoError(t, err)
	return c
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func hasRedshiftAttr[T schema.Attr](attrs []schema.Attr) bool {
	for _, attr := range attrs {
		if _, ok := attr.(T); ok {
			return true
		}
	}
	return false
}

func integrationComment(attrs []schema.Attr) string {
	for _, attr := range attrs {
		if c, ok := attr.(*schema.Comment); ok {
			return c.Text
		}
	}
	return ""
}

func integrationMaterializedView(t *testing.T, s *schema.Schema, name string) *redshift.MaterializedView {
	t.Helper()
	for _, object := range s.Objects {
		if m, ok := object.(*redshift.MaterializedView); ok && m.Name == name {
			return m
		}
	}
	t.Fatalf("materialized view %q was not inspected", name)
	return nil
}

func integrationDistStyle(attrs []schema.Attr) string {
	for _, attr := range attrs {
		if style, ok := attr.(*redshift.DistributionStyle); ok {
			return style.V
		}
	}
	return ""
}

func integrationDistKey(columns []*schema.Column) string {
	for _, column := range columns {
		if hasRedshiftAttr[*redshift.DistributionKey](column.Attrs) {
			return column.Name
		}
	}
	return ""
}

func integrationSortColumns(attrs []schema.Attr) []string {
	for _, attr := range attrs {
		if key, ok := attr.(*redshift.SortKey); ok {
			names := make([]string, len(key.Columns))
			for i, column := range key.Columns {
				names[i] = column.Name
			}
			return names
		}
	}
	return nil
}

func integrationAutoRefresh(attrs []schema.Attr) bool {
	for _, attr := range attrs {
		if options, ok := attr.(*redshift.MaterializedViewOptions); ok {
			return options.AutoRefresh
		}
	}
	return false
}
