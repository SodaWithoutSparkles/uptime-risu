package client

// The response types mirror the daemon's published documents (§10.2, §8.3.1)
// field for field, including the snake_case JSON keys. They are declared here
// rather than imported from internal/api because the API's types are
// unexported: the CLI depends on the wire contract, not on the server package.

// Snapshot is GET /api/v1/state (§10.2). Probe identifies the probe the
// document came from (D17); monitors and groups are the configured resources.
type Snapshot struct {
	Probe       Probe     `json:"probe"`
	GeneratedAt string    `json:"generated_at"`
	Monitors    []Monitor `json:"monitors"`
	Groups      []Group   `json:"groups"`
}

// Probe names the probe that produced a snapshot (§10.2, D17).
type Probe struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Monitor is one monitor's snapshot entry (§10.2). LastCheckAt and NextCheckAt
// are nil when the monitor has never been checked, or is not scheduled: null,
// not a zero timestamp.
type Monitor struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	State          string  `json:"state"`
	ResultClass    string  `json:"result_class"`
	LastCheckAt    *string `json:"last_check_at"`
	NextCheckAt    *string `json:"next_check_at"`
	LatencyMS      int64   `json:"latency_ms"`
	Error          string  `json:"error"`
	SchedulerLagMS int64   `json:"scheduler_lag_ms"`
	Enabled        bool    `json:"enabled"`
	Published      bool    `json:"published"`
	// Type is the monitor's declared check type (§5.2); "push" marks a monitor
	// whose observations arrive on its ingest endpoint instead of from a probe.
	Type string `json:"type"`
	// IntervalMS is the effective check / heartbeat period (§5.4.2).
	IntervalMS int64 `json:"interval_ms"`
	// MaxAgeMS is the effective staleness window (§5.4.4); for a push monitor
	// it is the missed-heartbeat deadline.
	MaxAgeMS int64 `json:"max_age_ms"`
}

// Group is one group's snapshot entry (§10.2, extended for §12.1). Children
// names both monitors and groups by id; the child counts, the effective quorum
// threshold and the weight evidence behind a WEIGHTED verdict are computed by
// the API.
type Group struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	State            string   `json:"state"`
	Policy           string   `json:"policy"`
	Tolerate         *int     `json:"tolerate_degraded"`
	DegradedFloor    int      `json:"degraded_floor"`
	DegradedChildren int      `json:"degraded_children"`
	QuorumThreshold  int      `json:"quorum_threshold"`
	UpChildren       int      `json:"up_children"`
	DownChildren     int      `json:"down_children"`
	UnknownChildren  int      `json:"unknown_children"`
	ConfigGeneration int64    `json:"config_generation"`
	Children         []string `json:"children"`
	// Weights is the configured weight of every enabled child (1 when unset).
	Weights map[string]int `json:"weights"`
	// AvailableWeight is Σw(UP) + Σw(DEGRADED) at the last evaluation.
	AvailableWeight int `json:"available_weight"`
	// UnknownWeight is Σw(UNKNOWN) at the last evaluation.
	UnknownWeight int `json:"unknown_weight"`
	// TotalWeight is Σw over every enabled child.
	TotalWeight int `json:"total_weight"`
}

// History is GET /api/v1/history (§8.3.1). Every availability figure carries
// Coverage and MaxObservationGapSeconds as well as the CoveredSeconds
// denominator, so a client can verify the arithmetic instead of trusting it.
type History struct {
	Resource                 Resource `json:"resource"`
	Window                   Window   `json:"window"`
	Availability             *float64 `json:"availability"`
	CoveredSeconds           int64    `json:"covered_seconds"`
	Coverage                 float64  `json:"coverage"`
	MaxObservationGapSeconds int64    `json:"max_observation_gap_seconds"`
	Observations             int      `json:"observations"`
	ConfigGeneration         int64    `json:"config_generation"`
	// Downsampled reports whether Intervals is a bucketed reduction of a window
	// with more segments than the chart cap.
	Downsampled bool `json:"downsampled"`
	// IntervalBucketSeconds is the largest bucket width when Downsampled, 0
	// otherwise.
	IntervalBucketSeconds int64      `json:"interval_bucket_seconds"`
	Intervals             []Interval `json:"intervals"`
	// Results is present only when the query asked for include=results.
	Results *[]Result `json:"results,omitempty"`
}

// Resource identifies the queried resource: a stable id plus the kind that
// disambiguates the monitor and group id spaces (§4.4).
type Resource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Window is the resolved query window, RFC 3339 UTC.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Interval is one closed state segment, clipped to the window.
type Interval struct {
	State string `json:"state"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// Result is one check result of the optional include=results projection.
type Result struct {
	At          string `json:"at"`
	OK          bool   `json:"ok"`
	ResultClass string `json:"result_class"`
	LatencyMS   int64  `json:"latency_ms"`
	Error       string `json:"error"`
}

// Incident is one incident document (§9.1, §10.2). ResolvedAt and
// AcknowledgedAt are null while the incident is open or unacknowledged;
// DurationSeconds is the bounded lifetime the API computed for the query.
type Incident struct {
	ID              int64    `json:"id"`
	Resource        Resource `json:"resource"`
	OpenedAt        string   `json:"opened_at"`
	ResolvedAt      *string  `json:"resolved_at"`
	AcknowledgedAt  *string  `json:"acknowledged_at"`
	ResultClass     string   `json:"result_class"`
	Class           string   `json:"class"`
	Cause           string   `json:"cause"`
	DurationSeconds int64    `json:"duration_seconds"`
	Open            bool     `json:"open"`
}

// IncidentList is GET /api/v1/incidents.
type IncidentList struct {
	Incidents []Incident `json:"incidents"`
}

// Silence is one alert silence (§9.1). Until is the exclusive end of the
// suppression window; Active reflects the daemon's clock at response time.
type Silence struct {
	ID        int64    `json:"id"`
	Resource  Resource `json:"resource"`
	CreatedAt string   `json:"created_at"`
	Until     string   `json:"until"`
	Reason    string   `json:"reason"`
	Active    bool     `json:"active"`
}

// SilenceList is GET /api/v1/alerts/silences.
type SilenceList struct {
	Silences []Silence `json:"silences"`
}
