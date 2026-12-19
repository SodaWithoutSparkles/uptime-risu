package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Notification job states (§9.3). A job is persisted before any delivery
// attempt; the dispatcher moves it from JobQueued to one of the terminal states
// below.
const (
	// JobQueued is the only state PendingJobs returns.
	JobQueued = "queued"
	// JobDelivered means the provider accepted the notification.
	JobDelivered = "delivered"
	// JobFailed means the retry budget was exhausted (or the attempt was not
	// retryable).
	JobFailed = "failed"
	// JobCoalesced means the job was absorbed by the coalescing window (§9.3);
	// it is not deferred.
	JobCoalesced = "coalesced"
	// JobSilenced means an active silence suppressed delivery; the incident is
	// untouched (§9.1).
	JobSilenced = "silenced"
	// JobRolledUp means an ancestor group's incident covers the child (§9.3).
	JobRolledUp = "rolled_up"
	// JobRateLimited means the destination's per-class budget was exhausted
	// (§9.3); the job is not deferred.
	JobRateLimited = "rate_limited"
	// JobObsolete means the job's incident was already resolved (or no longer
	// exists) when the job was dispatched, so a stale alert is discarded rather
	// than delivered. It is terminal and consumes no retry budget.
	JobObsolete = "obsolete"
)

// Incident and silence lookup failures. Callers match them with errors.Is.
var (
	// ErrIncidentOpen is returned by OpenIncident when an incident for the same
	// (resource_kind, resource_id) is already open. The partial unique index
	// incidents_open_uq is the backstop for the same rule (§9.1).
	ErrIncidentOpen = errors.New("store: incident already open")
	// ErrIncidentNotFound is returned when no incident matches.
	ErrIncidentNotFound = errors.New("store: incident not found")
	// ErrSilenceNotFound is returned when no silence matches.
	ErrSilenceNotFound = errors.New("store: silence not found")
)

// Incident classes (§9.1). They are derived from result_class on read; there is
// no class column, because the derivation is the only definition there is.
const (
	incidentClassConfigError       = "config_error"
	incidentClassTargetUnreachable = "target_unreachable"
)

const (
	// defaultIncidentLimit mirrors the API's default page size (§10.2).
	defaultIncidentLimit = 100
	// maxIncidentLimit bounds every list this package serves (§8.4: history
	// queries must not load unbounded datasets).
	maxIncidentLimit = 1000
)

// Incident is one row of incidents (§9.1, §8.1).
//
// ResolvedAt and AcknowledgedAt are zero while unset. Class is derived on read
// from ResultClass and is never stored: config_error stays config_error, and
// every other value — including "" when the class is unknown — is
// target_unreachable (§9.1).
type Incident struct {
	ID             int64
	ResourceKind   model.ResourceKind
	ResourceID     string
	OpenedAt       time.Time
	ResolvedAt     time.Time // zero = open
	AcknowledgedAt time.Time // zero = not acknowledged
	ResultClass    model.ResultClass
	Cause          model.Cause
	Class          string // derived: config_error | target_unreachable
}

// IncidentFilter selects incidents for Incidents. Zero fields mean "no
// constraint"; From and To bound opened_at inclusively.
type IncidentFilter struct {
	ResourceKind model.ResourceKind // "" = both
	ResourceID   string             // "" = all
	OpenOnly     bool
	// ResolvedOnly restricts the listing to closed incidents. OpenOnly and
	// ResolvedOnly cannot both be set (the API rejects that combination).
	ResolvedOnly bool
	From, To     time.Time
	Limit        int
	// Offset skips that many rows of the same ordering, so a caller can page
	// through a bounded listing. Negative values are clamped to zero.
	Offset int

	// Visible restricts the listing to the resources the caller may see. The
	// clause runs before LIMIT, so an inaccessible newer row cannot consume a
	// visible caller's page (D11.5). A nil slice is "no visibility
	// constraint", preserving the zero filter's meaning; a non-nil set — even
	// an empty one — restricts the listing, and an empty set matches nothing.
	Visible []model.ResourceRef
	// AllVisible disables the visibility restriction: every resource is
	// visible. It wins over Visible.
	AllVisible bool
}

// NotificationJob is one durable delivery job (§9.3). It is written in the same
// transaction as its incident, before any delivery attempt.
type NotificationJob struct {
	ID            int64
	IncidentID    int64
	Destination   string
	Event         string // opened | resolved
	State         string // queued | delivered | failed | coalesced | silenced | rolled_up | rate_limited | obsolete
	Attempts      int
	NextAttemptAt time.Time
	Payload       string
	CreatedAt     time.Time
	ResultClass   model.ResultClass
	LastError     string
	DeliveredAt   time.Time
	// LegacyDiagnostic reports that the payload predates diagnostic sanitization.
	LegacyDiagnostic bool
}

// DeliveryKey identifies one coalescing window (§9.3, D3): a destination, an
// incident and an event type. Coalescing is keyed on the whole tuple, so a
// correlated storm for one incident collapses while another incident's event —
// or the same incident's other event — still delivers. It needs no schema
// change: the job rows already carry all three columns.
type DeliveryKey struct {
	Destination string
	IncidentID  int64
	Event       string
}

// JobOutcome is the terminal or retry state FinishJob records. Zero timestamps
// and an empty error are stored as NULL. An attempt is charged before egress by
// ReserveAttempt, never here: the outcome can be lost while the send happened.
// Attempts is the reserved count (the job's count including this attempt), which
// FinishJob writes unchanged — it never increments it.
type JobOutcome struct {
	State         string
	At            time.Time
	NextAttemptAt time.Time
	Attempts      int
	LastError     string
	DeliveredAt   time.Time
}

// Silence suppresses notification delivery only (§9.1): incidents and resource
// state are unaffected. Until is exclusive: a silence is active while
// until_at > at.
type Silence struct {
	ID           int64
	ResourceKind model.ResourceKind
	ResourceID   string
	CreatedAt    time.Time
	Until        time.Time
	Reason       string
}

// SilenceFilter selects silences for SilencesPage. Zero fields mean "no
// constraint" (every silence, the default page); ActiveAt with IncludeExpired
// false keeps only currently active ones. Visible and AllVisible have the same
// meaning as in IncidentFilter: the caller's resource set is part of the query,
// before LIMIT (D11.5).
type SilenceFilter struct {
	ActiveAt       time.Time
	IncludeExpired bool
	Visible        []model.ResourceRef
	AllVisible     bool
	Limit          int
	Offset         int
}

// incidentColumns is the projection scanIncident expects, in order.
const incidentColumns = `id, resource_kind, resource_id, opened_at, resolved_at,
	acknowledged_at, result_class, cause`

// jobColumns is the projection scanJob expects, in order.
const jobColumns = `id, incident_id, destination, event, state, attempts,
	next_attempt_at, payload, created_at, result_class, last_error, delivered_at,
	COALESCE(id <= (SELECT CAST(value AS INTEGER) FROM metadata
	                WHERE key = '` + keyLegacyJobDiagnosticID + `'), 1)`

// silenceColumns is the projection scanSilence expects, in order.
const silenceColumns = `id, resource_kind, resource_id, created_at, until_at, reason`

// classFor derives an incident's class from its result class (§9.1). Every
// value other than config_error — empty included — is target_unreachable: the
// absence of a diagnostic is not evidence of a configuration fault.
func classFor(rc model.ResultClass) string {
	if rc == model.ResultConfigError {
		return incidentClassConfigError
	}
	return incidentClassTargetUnreachable
}

func scanIncident(s rowScanner) (*Incident, error) {
	var (
		in       Incident
		kind     string
		id       string
		openedAt string
		resolved sql.NullString
		ack      sql.NullString
		class    sql.NullString
		cause    sql.NullString
	)
	if err := s.Scan(&in.ID, &kind, &id, &openedAt, &resolved, &ack, &class, &cause); err != nil {
		return nil, err
	}
	in.ResourceKind = model.ResourceKind(kind)
	in.ResourceID = id
	in.ResultClass = model.ResultClass(class.String)
	in.Cause = model.Cause(cause.String)
	in.Class = classFor(in.ResultClass)

	var err error
	if in.OpenedAt, err = ParseTime(openedAt); err != nil {
		return nil, err
	}
	if resolved.Valid {
		if in.ResolvedAt, err = ParseTime(resolved.String); err != nil {
			return nil, err
		}
	}
	if ack.Valid {
		if in.AcknowledgedAt, err = ParseTime(ack.String); err != nil {
			return nil, err
		}
	}
	return &in, nil
}

func scanJob(s rowScanner) (*NotificationJob, error) {
	var (
		j         NotificationJob
		incident  sql.NullInt64
		state     string
		event     sql.NullString
		next      sql.NullString
		payload   sql.NullString
		createdAt string
		class     sql.NullString
		lastErr   sql.NullString
		delivered sql.NullString
	)
	if err := s.Scan(&j.ID, &incident, &j.Destination, &event, &state, &j.Attempts,
		&next, &payload, &createdAt, &class, &lastErr, &delivered, &j.LegacyDiagnostic); err != nil {
		return nil, err
	}
	j.IncidentID = incident.Int64
	j.Event = event.String
	j.State = state
	j.Payload = payload.String
	j.ResultClass = model.ResultClass(class.String)
	j.LastError = lastErr.String

	var err error
	if j.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if next.Valid {
		if j.NextAttemptAt, err = ParseTime(next.String); err != nil {
			return nil, err
		}
	}
	if delivered.Valid {
		if j.DeliveredAt, err = ParseTime(delivered.String); err != nil {
			return nil, err
		}
	}
	return &j, nil
}

func scanSilence(s rowScanner) (*Silence, error) {
	var (
		si        Silence
		kind      string
		id        string
		createdAt string
		untilAt   string
		reason    sql.NullString
	)
	if err := s.Scan(&si.ID, &kind, &id, &createdAt, &untilAt, &reason); err != nil {
		return nil, err
	}
	si.ResourceKind = model.ResourceKind(kind)
	si.ResourceID = id
	si.Reason = reason.String

	var err error
	if si.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if si.Until, err = ParseTime(untilAt); err != nil {
		return nil, err
	}
	return &si, nil
}

// clampLimit bounds a caller-supplied list size (§8.4). A non-positive limit
// means "the default page", not "unlimited".
func clampLimit(limit int) int {
	if limit <= 0 {
		return defaultIncidentLimit
	}
	if limit > maxIncidentLimit {
		return maxIncidentLimit
	}
	return limit
}

// clampOffset keeps a page offset non-negative (§10.2, D10.9). A negative
// offset names no row, so zero is the only sensible page.
func clampOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

// maxVisibleRefsPerStatement bounds the bind parameters of one visibility
// statement (D12.5). Each ref is one text parameter, so 20,000 stays
// comfortably under SQLite's 32,766-variable limit while leaving headroom for
// the listing's own filters and both page bounds.
const maxVisibleRefsPerStatement = 20000

// visibleKey encodes a ref as the single text a visibility statement binds. The
// kind never contains a colon, so "kind:id" is injective: two distinct refs can
// never collide on one key (D12.5).
func visibleKey(ref model.ResourceRef) string {
	return string(ref.Kind) + ":" + ref.ID
}

// visibilitySQL builds the visibility restriction of one statement (D11.5,
// D12.5). It runs before LIMIT, so an inaccessible row never consumes a
// visible caller's page. Each ref binds exactly one parameter; refs must be
// non-empty, because an empty IN list is a syntax error.
func visibilitySQL(refs []model.ResourceRef) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, len(refs))
	b.WriteString(" AND (resource_kind || ':' || resource_id) IN (")
	for i, ref := range refs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("?")
		args = append(args, visibleKey(ref))
	}
	b.WriteString(")")
	return b.String(), args
}

// pageVisible answers a listing restricted to the caller's resource set
// (D11.5, D12.5).
//
// all means every resource is visible, and a nil visible keeps the filter's
// zero-value "no constraint" meaning; either way the query runs unrestricted. A
// non-nil empty set matches nothing, so a caller with no granted resources gets
// an empty page rather than a leak. Otherwise the set runs as one statement
// while it fits maxVisibleRefsPerStatement, and as one query per chunk when it
// does not: each chunk is bounded to limit+offset rows, and the results are
// merged into the documented order, deduped by id and sliced to the requested
// page. Merging is enough because a chunk's own first limit+offset rows contain
// its share of the global prefix.
func pageVisible[T any](visible []model.ResourceRef, all bool, limit, offset int,
	query func(vis []model.ResourceRef, limit, offset int) ([]T, error),
	newer func(a, b T) bool, id func(T) int64,
) ([]T, error) {
	limit = clampLimit(limit)
	offset = clampOffset(offset)
	if all || visible == nil {
		return query(nil, limit, offset)
	}
	if len(visible) == 0 {
		return []T{}, nil
	}
	if len(visible) <= maxVisibleRefsPerStatement {
		return query(visible, limit, offset)
	}

	want := limit + offset
	merged := make([]T, 0, want)
	seen := make(map[int64]bool, want)
	for start := 0; start < len(visible); start += maxVisibleRefsPerStatement {
		end := min(start+maxVisibleRefsPerStatement, len(visible))
		rows, err := query(visible[start:end], want, 0)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			key := id(row)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, row)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return newer(merged[i], merged[j]) })
	if offset >= len(merged) {
		return []T{}, nil
	}
	merged = merged[offset:]
	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, nil
}

// nullIfZeroTime maps the zero time to SQL NULL, so "not set" is
// distinguishable from an actual timestamp.
func nullIfZeroTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return FormatTime(t)
}

// OpenIncident writes an incident and its notification jobs in ONE transaction
// (§9.1, §9.3): the jobs are durable before any delivery attempt, and a failed
// job insert cannot leave an incident behind without the notifications it owed.
//
// jobs[i].IncidentID is set to the new incident's id. A missing State defaults
// to JobQueued and a missing CreatedAt comes from the injected clock (D23).
//
// If an incident for the same (resource_kind, resource_id) is already open the
// call fails with an error wrapping ErrIncidentOpen and writes nothing. The
// check runs first so the caller gets a typed error; the partial unique index
// incidents_open_uq is the concurrent backstop.
func (db *DB) OpenIncident(ctx context.Context, in Incident, jobs []NotificationJob) (int64, error) {
	if in.ResourceKind == "" {
		return 0, errors.New("store: open incident: empty resource kind")
	}
	if in.ResourceID == "" {
		return 0, errors.New("store: open incident: empty resource id")
	}

	var id int64
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var open int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM incidents
			  WHERE resource_kind = ? AND resource_id = ? AND resolved_at IS NULL`,
			string(in.ResourceKind), in.ResourceID).Scan(&open); err != nil {
			return fmt.Errorf("store: check open incident for %s %s: %w",
				in.ResourceKind, in.ResourceID, err)
		}
		if open > 0 {
			return fmt.Errorf("store: open incident for %s %s: %w",
				in.ResourceKind, in.ResourceID, ErrIncidentOpen)
		}

		res, err := tx.ExecContext(ctx,
			`INSERT INTO incidents
				(resource_kind, resource_id, opened_at, resolved_at, acknowledged_at, result_class, cause)
			 VALUES (?, ?, ?, NULL, NULL, ?, ?)`,
			string(in.ResourceKind), in.ResourceID, FormatTime(in.OpenedAt),
			nullIfEmpty(string(in.ResultClass)), nullIfEmpty(string(in.Cause)))
		if err != nil {
			return fmt.Errorf("store: insert incident for %s %s: %w",
				in.ResourceKind, in.ResourceID, err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("store: incident id for %s %s: %w",
				in.ResourceKind, in.ResourceID, err)
		}
		return db.insertJobs(ctx, tx, id, jobs)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// insertJobs appends the jobs of one incident inside the caller's transaction
// and stamps each with the incident id.
//
// An opened-event payload is rendered by the lifecycle before the incident
// exists, so its incident_id is 0 at that point. The store stamps the real id
// into the durable payload in this same transaction, so a row can never be read
// (or retried after a restart) carrying an incident id that does not match
// notification_jobs.incident_id. The patch is a generic JSON key write: a
// payload that is not a JSON object, or that has no incident_id key, is left
// untouched.
func (db *DB) insertJobs(ctx context.Context, tx *sql.Tx, incidentID int64, jobs []NotificationJob) error {
	for i := range jobs {
		j := &jobs[i]
		j.IncidentID = incidentID
		state := j.State
		if state == "" {
			state = JobQueued
		}
		createdAt := j.CreatedAt
		if createdAt.IsZero() {
			createdAt = db.clk.Now()
		}
		payload := stampIncidentID(j.Payload, incidentID)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notification_jobs
				(incident_id, destination, event, state, attempts, next_attempt_at,
				 payload, created_at, result_class, delivered_at, last_error)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL)`,
			incidentID, j.Destination, nullIfEmpty(j.Event), state, j.Attempts,
			nullIfZeroTime(j.NextAttemptAt), nullIfEmpty(payload),
			FormatTime(createdAt), nullIfEmpty(string(j.ResultClass))); err != nil {
			return fmt.Errorf("store: insert notification job for incident %d: %w", incidentID, err)
		}
	}
	return nil
}

// stampIncidentID rewrites the incident_id of a persisted job payload so the
// stored body agrees with notification_jobs.incident_id. It is deliberately
// format-agnostic: JSON object in, same keys out, with incident_id set to id.
func stampIncidentID(payload string, id int64) string {
	if payload == "" {
		return payload
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &obj); err != nil {
		return payload
	}
	if _, ok := obj["incident_id"]; !ok {
		return payload
	}
	obj["incident_id"] = json.RawMessage(strconv.FormatInt(id, 10))
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return string(out)
}

// ResolveIncident closes the open incident for (kind, id) and inserts the
// resolved-event jobs in ONE transaction, returning the resolved row.
//
// Exactly the open row is closed; an already-resolved (or absent) incident
// yields ErrIncidentNotFound and writes nothing. jobs[i].IncidentID is set to
// the resolved incident's id.
func (db *DB) ResolveIncident(ctx context.Context, kind model.ResourceKind, id string, at time.Time, jobs []NotificationJob) (*Incident, error) {
	var out *Incident
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row, err := scanIncident(tx.QueryRowContext(ctx,
			`SELECT `+incidentColumns+` FROM incidents
			  WHERE resource_kind = ? AND resource_id = ? AND resolved_at IS NULL
			  ORDER BY opened_at DESC, id DESC LIMIT 1`,
			string(kind), id))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: resolve incident for %s %s: %w", kind, id, ErrIncidentNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: read open incident for %s %s: %w", kind, id, err)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE incidents SET resolved_at = ? WHERE id = ?`,
			FormatTime(at), row.ID); err != nil {
			return fmt.Errorf("store: resolve incident %d: %w", row.ID, err)
		}
		row.ResolvedAt = at.UTC().Truncate(time.Second)

		if err := db.insertJobs(ctx, tx, row.ID, jobs); err != nil {
			return err
		}
		out = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// OpenIncidentFor returns the open incident of (kind, id), or false when there
// is none. It is a read and never writes.
func (db *DB) OpenIncidentFor(ctx context.Context, kind model.ResourceKind, id string) (*Incident, bool, error) {
	in, err := scanIncident(db.rdb.QueryRowContext(ctx,
		`SELECT `+incidentColumns+` FROM incidents
		  WHERE resource_kind = ? AND resource_id = ? AND resolved_at IS NULL
		  ORDER BY opened_at DESC, id DESC LIMIT 1`,
		string(kind), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: read open incident for %s %s: %w", kind, id, err)
	}
	return in, true, nil
}

const hasOpenIncidentQuery = `SELECT 1 FROM incidents
	WHERE resource_kind = ? AND resource_id = ? AND resolved_at IS NULL
	LIMIT 1`

// HasOpenIncident reports whether the resource currently has an open incident,
// using the partial unique index without sorting or scanning the full row.
func (db *DB) HasOpenIncident(ctx context.Context, kind model.ResourceKind, id string) (bool, error) {
	var one int
	err := db.rdb.QueryRowContext(ctx, hasOpenIncidentQuery, string(kind), id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check open incident for %s %s: %w", kind, id, err)
	}
	return true, nil
}

// Incidents lists incidents newest opened first (§10.2). Every filter is
// optional; the result is bounded to maxIncidentLimit. A visibility set is
// applied in SQL, before LIMIT, so the LIMIT already counts only visible rows
// (D11.5); a set too large for one statement's parameters is queried in chunks
// and merged (D12.5). It reads through the read pool, so it never blocks the
// writer.
func (db *DB) Incidents(ctx context.Context, f IncidentFilter) ([]Incident, error) {
	return pageVisible(f.Visible, f.AllVisible, f.Limit, f.Offset,
		func(vis []model.ResourceRef, limit, offset int) ([]Incident, error) {
			return db.incidentsPage(ctx, f, vis, limit, offset)
		},
		func(a, b Incident) bool {
			if !a.OpenedAt.Equal(b.OpenedAt) {
				return a.OpenedAt.After(b.OpenedAt)
			}
			return a.ID > b.ID
		},
		func(in Incident) int64 { return in.ID },
	)
}

// incidentsPage runs one incidents statement with the given visibility set,
// which pageVisible has already bounded to one statement's parameters. A nil
// set adds no restriction.
func (db *DB) incidentsPage(ctx context.Context, f IncidentFilter, vis []model.ResourceRef, limit, offset int) ([]Incident, error) {
	query := `SELECT ` + incidentColumns + ` FROM incidents WHERE 1 = 1`
	args := make([]any, 0, 8)
	if f.ResourceKind != "" {
		query += ` AND resource_kind = ?`
		args = append(args, string(f.ResourceKind))
	}
	if f.ResourceID != "" {
		query += ` AND resource_id = ?`
		args = append(args, f.ResourceID)
	}
	if f.OpenOnly {
		query += ` AND resolved_at IS NULL`
	}
	if f.ResolvedOnly {
		query += ` AND resolved_at IS NOT NULL`
	}
	if !f.From.IsZero() {
		query += ` AND opened_at >= ?`
		args = append(args, FormatTime(f.From))
	}
	if !f.To.IsZero() {
		query += ` AND opened_at <= ?`
		args = append(args, FormatTime(f.To))
	}
	if len(vis) > 0 {
		clause, visArgs := visibilitySQL(vis)
		query += clause
		args = append(args, visArgs...)
	}
	query += ` ORDER BY opened_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := db.rdb.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list incidents: %w", err)
	}
	defer rows.Close()

	out := make([]Incident, 0)
	for rows.Next() {
		in, err := scanIncident(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan incident row: %w", err)
		}
		out = append(out, *in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list incidents: %w", err)
	}
	return out, nil
}

// IncidentByID returns one incident, or ErrIncidentNotFound.
func (db *DB) IncidentByID(ctx context.Context, id int64) (*Incident, error) {
	in, err := scanIncident(db.rdb.QueryRowContext(ctx,
		`SELECT `+incidentColumns+` FROM incidents WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: incident %d: %w", id, ErrIncidentNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("store: read incident %d: %w", id, err)
	}
	return in, nil
}

// AcknowledgeIncident records at as the acknowledgement time and returns the
// row. It is idempotent: the first acknowledgement wins and later calls keep
// that timestamp. It never resolves the incident (§9.1). An unknown id yields
// ErrIncidentNotFound.
func (db *DB) AcknowledgeIncident(ctx context.Context, id int64, at time.Time) (*Incident, error) {
	var out *Incident
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		in, err := scanIncident(tx.QueryRowContext(ctx,
			`SELECT `+incidentColumns+` FROM incidents WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: acknowledge incident %d: %w", id, ErrIncidentNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: read incident %d: %w", id, err)
		}

		if in.AcknowledgedAt.IsZero() {
			if _, err := tx.ExecContext(ctx,
				`UPDATE incidents SET acknowledged_at = ? WHERE id = ?`,
				FormatTime(at), id); err != nil {
				return fmt.Errorf("store: acknowledge incident %d: %w", id, err)
			}
			in.AcknowledgedAt = at.UTC().Truncate(time.Second)
		}
		out = in
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PendingJobs returns queued jobs whose next attempt is due at now, oldest
// first (§9.3). A NULL next_attempt_at is due immediately. limit is bounded to
// maxIncidentLimit; a non-positive limit returns no jobs.
func (db *DB) PendingJobs(ctx context.Context, now time.Time, limit int) ([]NotificationJob, error) {
	if limit <= 0 {
		return nil, nil
	}
	if limit > maxIncidentLimit {
		limit = maxIncidentLimit
	}

	rows, err := db.rdb.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM notification_jobs
		  WHERE state = ?
		    AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		  ORDER BY created_at, id LIMIT ?`,
		JobQueued, FormatTime(now), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list pending jobs: %w", err)
	}
	defer rows.Close()

	out := make([]NotificationJob, 0, limit)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan notification job: %w", err)
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list pending jobs: %w", err)
	}
	return out, nil
}

// FinishJob records a job's outcome (§9.3): its state, attempt count,
// next_attempt_at and last_error, and delivered_at when it was delivered. It
// does not touch the attempt ledger and does not increment attempts: an attempt
// is charged before egress by ReserveAttempt, which also advances the counter, so
// the outcome can be lost while the send happened. o.Attempts is the reserved
// count and is written unchanged.
func (db *DB) FinishJob(ctx context.Context, id int64, o JobOutcome) error {
	if o.State == "" {
		return errors.New("store: finish job: empty state")
	}
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// next_attempt_at is a future deadline: round it up so a retry can never
		// be due before the delay elapsed. The recorded instants (At and
		// DeliveredAt) keep the downward truncation of a real observation time.
		var next any
		if !o.NextAttemptAt.IsZero() {
			next = FormatTimeCeil(o.NextAttemptAt)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE notification_jobs
			    SET state = ?, attempts = ?, next_attempt_at = ?,
			        last_error = ?, delivered_at = ?
			  WHERE id = ?`,
			o.State, o.Attempts, next,
			nullIfEmpty(o.LastError), nullIfZeroTime(o.DeliveredAt), id); err != nil {
			return fmt.Errorf("store: finish job %d: %w", id, err)
		}
		return nil
	})
}

// testBudgetCountRows is a test seam: when non-nil it receives the number of rows
// the bounded budget subquery produced, before the limit comparison. It lets a
// test prove the count stops at the LIMIT bound instead of reading the whole
// window. It is nil in production, so the reservation is unchanged.
var testBudgetCountRows func(rows int)

// cleanupAllowance is the send tail a provider may still be inside after the
// send deadline: a notification script killed at the deadline can spend up to
// one exec.Cmd.WaitDelay draining the inherited output pipes, which is one
// second (notify's scriptWaitDelay). The fallback next_attempt_at includes it,
// so a lost outcome write cannot make the job due while that cleanup could still
// be running.
const cleanupAllowance = time.Second

// ReserveAttempt durably charges one delivery attempt before egress and checks
// the destination's rate-limit budget in the SAME writer transaction (§9.3).
//
// The rate limit is a budget on attempts, so the charge is recorded before the
// provider is called: a request that reached the provider followed by a
// cancellation or a failed outcome write must still consume the budget, or the
// next tick would send again. One transaction holds the count and the insert, so
// two ticks cannot both observe room and then both charge.
//
// The charge instant is read from the injected clock INSIDE the transaction,
// after the request has waited for the single writer. A budget decision taken
// earlier could be stale by the time it commits, and a timestamp taken by the
// caller before queueing could age the charge out of the window while it waited.
//
// The send deadline is derived from that same instant: sendDeadline is
// at + timeout. It therefore starts when the attempt is charged, not when the
// caller decided to charge it, so a wait for the writer is not spent against the
// send allowance. The caller bounds the provider call by the returned instant
// and bases every later decision on it; the writer wait cannot make it elapse
// before the charge commits.
//
// limit <= 0 or window <= 0 disables the budget (a hand-built configuration uses
// zero). When the budget is spent the call returns charged=false, a zero
// deadline and writes nothing at all.
//
// The window is bounded at both ends, [at-window, at]. A charge timestamped after
// the current clock reading is not evidence of a send inside this window — a
// clock rollback can leave one in the future — and counting it would suppress
// alerts until the clock caught up. Only attempts at or before the decision
// instant count.
//
// The attempt row is an immutable event. The same transaction advances the job's
// attempts column, the max_attempts counter: FinishJob used to be the only writer
// of that column, so an outcome write that never landed left the job queued at
// its old count and a later tick could send it again. It also sets
// next_attempt_at to ceil(sendDeadline + cleanupAllowance + retryDelay) as the
// fallback deadline a lost outcome write leaves behind. The cleanup allowance is
// the provider's post-deadline tail (a script's WaitDelay), so the retry cannot
// run while the previous attempt's cleanup could still be executing. A delivered,
// queued or failed outcome overwrites the fallback.
//
// A timeout <= 0 is a zero send allowance: the deadline is the charge instant. A
// caller that bounds nothing is still charged a fallback, because the attempt it
// just spent is what must not repeat early.
//
// destination and result_class come from the job row, not the caller, so the
// event is attributed exactly as the job was written, and an empty result_class
// is stored as ”. A missing job is an error rather than a silent no-op: an
// unchargeable send would escape the budget, and the failed transaction leaves
// both the ledger and the job untouched.
func (db *DB) ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (charged bool, sendDeadline time.Time, err error) {
	err = db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var destination, class string
		err := tx.QueryRowContext(ctx,
			`SELECT destination, COALESCE(result_class, '')
			   FROM notification_jobs WHERE id = ?`, jobID).Scan(&destination, &class)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: reserve attempt: job %d not found: %w", jobID, sql.ErrNoRows)
		}
		if err != nil {
			return fmt.Errorf("store: reserve attempt: read job %d: %w", jobID, err)
		}

		at := db.clk.Now()

		if limit > 0 && window > 0 {
			var n int
			// The subquery stops after `limit` matches, so the scan is bounded by
			// the budget rather than the window's size: the answer only needs
			// "at least limit". Both ends: an attempt stamped after at (a clock
			// rollback can leave one in the future) is not evidence of a send in
			// this window.
			if err := tx.QueryRowContext(ctx,
				`SELECT count(*) FROM (
				    SELECT 1 FROM notification_attempts
				     WHERE destination = ? AND result_class = ?
				       AND at >= ? AND at <= ?
				     LIMIT ?
				 )`,
				destination, class, FormatTime(at.Add(-window)), FormatTime(at), limit).Scan(&n); err != nil {
				return fmt.Errorf("store: reserve attempt for job %d: count window: %w", jobID, err)
			}
			if testBudgetCountRows != nil {
				testBudgetCountRows(n)
			}
			if n >= limit {
				// Budget spent: no writes, and the transaction still commits
				// empty so the caller sees a clean charged=false.
				return nil
			}
		}

		// The send allowance starts here, inside the transaction: the wait for
		// the single writer is not send time, so it must not consume the budget
		// the provider is later given.
		sendDeadline = at.Add(timeout)

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notification_attempts (destination, result_class, at)
			 VALUES (?, ?, ?)`,
			destination, class, FormatTime(at)); err != nil {
			return fmt.Errorf("store: reserve attempt for job %d: %w", jobID, err)
		}
		// The fallback covers the provider's own deadline plus its cleanup tail
		// plus the retry delay, rounded up: a future deadline must never be
		// stored earlier than requested.
		next := FormatTimeCeil(sendDeadline.Add(cleanupAllowance).Add(retryDelay))
		if _, err := tx.ExecContext(ctx,
			`UPDATE notification_jobs
			    SET attempts = attempts + 1,
			        next_attempt_at = ?
			  WHERE id = ?`,
			next, jobID); err != nil {
			return fmt.Errorf("store: reserve attempt for job %d: advance job: %w", jobID, err)
		}
		charged = true
		return nil
	})
	if err != nil {
		return false, time.Time{}, err
	}
	return charged, sendDeadline, nil
}

// AttemptsSince counts delivery attempts to destination for one result_class at
// or after since. It counts attempt events, not jobs: one job retried several
// times consumes several units, so a failing destination cannot escape the
// budget by retrying. Rate limiting is keyed on result_class so a
// config_error burst cannot consume another class's budget (§9.3).
func (db *DB) AttemptsSince(ctx context.Context, destination string, class model.ResultClass, since time.Time) (int, error) {
	var n int
	err := db.rdb.QueryRowContext(ctx,
		`SELECT count(*) FROM notification_attempts
		  WHERE destination = ? AND result_class = ? AND at >= ?`,
		destination, string(class), FormatTime(since)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count attempts to %s since %s: %w", destination, FormatTime(since), err)
	}
	return n, nil
}

// LastDelivery returns the newest delivered_at for key's destination, incident
// and event, or false when that tuple has never delivered. It feeds the
// coalescing window (§9.3): the window follows the incident and event type, not
// just the destination, so one incident's coalesced storm never absorbs another
// incident's notification.
func (db *DB) LastDelivery(ctx context.Context, key DeliveryKey) (time.Time, bool, error) {
	var raw sql.NullString
	err := db.rdb.QueryRowContext(ctx,
		`SELECT MAX(delivered_at) FROM notification_jobs
		  WHERE state = ? AND destination = ? AND incident_id = ?
		    AND COALESCE(event, '') = ? AND delivered_at IS NOT NULL`,
		JobDelivered, key.Destination, key.IncidentID, key.Event).Scan(&raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf(
			"store: last delivery to %s for incident %d event %q: %w",
			key.Destination, key.IncidentID, key.Event, err)
	}
	if !raw.Valid {
		return time.Time{}, false, nil
	}
	last, err := ParseTime(raw.String)
	if err != nil {
		return time.Time{}, false, err
	}
	return last, true, nil
}

// CreateSilence records a silence and returns its id (§9.1). CreatedAt comes
// from the injected clock when zero; Until is required, rounded up to a whole
// UTC second (at most 9999-12-31T23:59:59Z), and must be after CreatedAt. A
// silence suppresses delivery only — it never prevents an incident or a job
// from being written.
func (db *DB) CreateSilence(ctx context.Context, s Silence) (int64, error) {
	if s.ResourceKind == "" {
		return 0, errors.New("store: create silence: empty resource kind")
	}
	if s.ResourceID == "" {
		return 0, errors.New("store: create silence: empty resource id")
	}
	if s.Until.IsZero() {
		return 0, errors.New("store: create silence: until is required")
	}

	createdAt := s.CreatedAt
	if createdAt.IsZero() {
		createdAt = db.clk.Now()
	}
	rawCreatedAt := createdAt.UTC()
	createdAt = rawCreatedAt.Truncate(time.Second)
	until := CeilTime(s.Until)
	if until.Year() > 9999 {
		return 0, fmt.Errorf("store: create silence: until %s exceeds 9999-12-31T23:59:59Z", FormatTime(until))
	}
	if !s.Until.After(rawCreatedAt) {
		return 0, fmt.Errorf("store: create silence: until %s is not after created_at %s",
			s.Until.UTC().Format(time.RFC3339Nano), rawCreatedAt.Format(time.RFC3339Nano))
	}
	if !until.After(createdAt) {
		return 0, fmt.Errorf("store: create silence: until %s is not after created_at %s",
			FormatTime(until), FormatTime(createdAt))
	}

	var id int64
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO silences (resource_kind, resource_id, created_at, until_at, reason)
			 VALUES (?, ?, ?, ?, ?)`,
			string(s.ResourceKind), s.ResourceID, FormatTime(createdAt), FormatTime(until),
			nullIfEmpty(s.Reason))
		if err != nil {
			return fmt.Errorf("store: insert silence for %s %s: %w", s.ResourceKind, s.ResourceID, err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("store: silence id for %s %s: %w", s.ResourceKind, s.ResourceID, err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// Silences lists silences newest first. With a non-zero activeAt and
// includeExpired false, only silences with until_at > activeAt are returned;
// otherwise every row is included. The result is bounded. It is the offset-0,
// unrestricted form of SilencesPage.
func (db *DB) Silences(ctx context.Context, activeAt time.Time, includeExpired bool, limit int) ([]Silence, error) {
	return db.SilencesPage(ctx, SilenceFilter{
		ActiveAt:       activeAt,
		IncludeExpired: includeExpired,
		Limit:          limit,
	})
}

// SilencesPage is Silences with a page offset and an optional visibility
// restriction (§10.2, D10.9, D11.5): it skips offset rows of the same ordering,
// and the caller's resource set is applied in SQL before LIMIT, so an
// inaccessible newer row cannot consume a visible caller's page. A negative
// offset is clamped to zero. A set too large for one statement's parameters is
// queried in chunks and merged (D12.5).
func (db *DB) SilencesPage(ctx context.Context, f SilenceFilter) ([]Silence, error) {
	return pageVisible(f.Visible, f.AllVisible, f.Limit, f.Offset,
		func(vis []model.ResourceRef, limit, offset int) ([]Silence, error) {
			return db.silencesPage(ctx, f, vis, limit, offset)
		},
		func(a, b Silence) bool {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.After(b.CreatedAt)
			}
			return a.ID > b.ID
		},
		func(si Silence) int64 { return si.ID },
	)
}

// silencesPage runs one silences statement with the given visibility set, which
// pageVisible has already bounded to one statement's parameters. A nil set adds
// no restriction.
func (db *DB) silencesPage(ctx context.Context, f SilenceFilter, vis []model.ResourceRef, limit, offset int) ([]Silence, error) {
	query := `SELECT ` + silenceColumns + ` FROM silences WHERE 1 = 1`
	args := make([]any, 0, 4)
	if !f.ActiveAt.IsZero() && !f.IncludeExpired {
		query += ` AND until_at > ?`
		args = append(args, FormatTime(f.ActiveAt))
	}
	if len(vis) > 0 {
		clause, visArgs := visibilitySQL(vis)
		query += clause
		args = append(args, visArgs...)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := db.rdb.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list silences: %w", err)
	}
	defer rows.Close()

	out := make([]Silence, 0)
	for rows.Next() {
		si, err := scanSilence(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan silence row: %w", err)
		}
		out = append(out, *si)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list silences: %w", err)
	}
	return out, nil
}

// SilenceByID returns one silence, or (nil, nil) when no row has that id. It is
// a plain row read: it does not filter on until_at, so an expired silence is
// still returned.
func (db *DB) SilenceByID(ctx context.Context, id int64) (*Silence, error) {
	si, err := scanSilence(db.rdb.QueryRowContext(ctx,
		`SELECT `+silenceColumns+` FROM silences WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read silence %d: %w", id, err)
	}
	return si, nil
}

// ActiveSilence returns the active silence covering (kind, id) at at whose
// until_at is greatest, or false. until_at is exclusive, so a silence stops
// suppressing at exactly until_at.
//
// The choice is by coverage, not by creation order: overlapping silences are
// allowed, and picking the most recently created one can return a short silence
// that expires during the read while an older, longer one still covers the
// instant. Answering with the longest coverage leaves the dispatcher the widest
// window to decide in, and it re-reads the clock after the lookup.
func (db *DB) ActiveSilence(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*Silence, bool, error) {
	si, err := scanSilence(db.rdb.QueryRowContext(ctx,
		`SELECT `+silenceColumns+` FROM silences
		  WHERE resource_kind = ? AND resource_id = ? AND until_at > ?
		  ORDER BY until_at DESC, id DESC LIMIT 1`,
		string(kind), id, FormatTime(at)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: read active silence for %s %s: %w", kind, id, err)
	}
	return si, true, nil
}

// DeleteSilence removes a silence, or returns ErrSilenceNotFound when it is
// already gone. Deletion changes nothing but the silence row itself.
func (db *DB) DeleteSilence(ctx context.Context, id int64) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM silences WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("store: delete silence %d: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: delete silence %d: %w", id, err)
		}
		if n == 0 {
			return fmt.Errorf("store: delete silence %d: %w", id, ErrSilenceNotFound)
		}
		return nil
	})
}
