package store

import (
	"context"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// ResourceIDs returns every resource that has at least one row in the
// transitions log, as distinct (kind, id) pairs ordered by kind and then id.
//
// The transition log is the authority for "a resource existed": every monitor
// and group gets its first transition when it is first observed, and retention
// keeps transitions indefinitely by default (§8.2). A resource whose transitions
// have all been pruned is absent, which is the honest answer — there is no
// history left to maintain.
//
// The result is deterministic so callers that iterate it (the maintenance
// pass) process resources in a stable order, independent of rowid or insertion
// order. The query runs on the read-only pool and never blocks the writer.
func (db *DB) ResourceIDs(ctx context.Context) ([]model.ResourceRef, error) {
	rows, err := db.rdb.QueryContext(ctx, `
		SELECT DISTINCT resource_kind, resource_id
		  FROM transitions
		 ORDER BY resource_kind ASC, resource_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: read resource ids: %w", err)
	}
	defer rows.Close()

	var out []model.ResourceRef
	for rows.Next() {
		var (
			kind string
			id   string
		)
		if err := rows.Scan(&kind, &id); err != nil {
			return nil, fmt.Errorf("store: scan resource id: %w", err)
		}
		out = append(out, model.ResourceRef{Kind: model.ResourceKind(kind), ID: id})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read resource ids: %w", err)
	}
	return out, nil
}
