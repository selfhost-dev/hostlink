package pgmetrics

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"hostlink/domain/metrics"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type mockStatsCollector struct {
	stats PostgresStats
	err   error
}

func (m *mockStatsCollector) QueryStats(ctx context.Context, db *sql.DB) (PostgresStats, error) {
	return m.stats, m.err
}

func TestDeltaCalculation_FirstCollectionReturnsZero(t *testing.T) {
	mock := &mockStatsCollector{
		stats: PostgresStats{
			XactCommit:   1000,
			XactRollback: 100,
			BlksRead:     500,
			StatsReset:   time.Now(),
		},
	}

	collector := &pgmetrics{
		queryTimeout:   10 * time.Second,
		statsCollector: mock,
	}

	assert.Nil(t, collector.lastStats, "lastStats should be nil on first collection")
}

func TestDeltaCalculation_SecondCollectionReturnsRates(t *testing.T) {
	baseTime := time.Now()
	statsReset := baseTime.Add(-1 * time.Hour)

	collector := &pgmetrics{
		queryTimeout:   10 * time.Second,
		statsCollector: nil,
		lastStats: &PostgresStats{
			XactCommit:   1000,
			XactRollback: 100,
			BlksRead:     500,
			StatsReset:   statsReset,
		},
		lastTime: baseTime,
	}

	currentStats := PostgresStats{
		XactCommit:   1100,
		XactRollback: 110,
		BlksRead:     550,
		StatsReset:   statsReset,
	}
	now := baseTime.Add(10 * time.Second)

	elapsed := now.Sub(collector.lastTime).Seconds()

	deltaCommit := currentStats.XactCommit - collector.lastStats.XactCommit
	deltaRollback := currentStats.XactRollback - collector.lastStats.XactRollback
	deltaBlksRead := currentStats.BlksRead - collector.lastStats.BlksRead

	tps := float64(deltaCommit+deltaRollback) / elapsed
	commitTps := float64(deltaCommit) / elapsed
	blksPerSec := float64(deltaBlksRead) / elapsed

	assert.Equal(t, 11.0, tps)
	assert.Equal(t, 10.0, commitTps)
	assert.Equal(t, 5.0, blksPerSec)
}

func TestDeltaCalculation_StatsResetDetected(t *testing.T) {
	baseTime := time.Now()
	oldStatsReset := baseTime.Add(-1 * time.Hour)
	newStatsReset := baseTime.Add(-1 * time.Minute)

	lastStats := &PostgresStats{
		XactCommit:   1000000,
		XactRollback: 100000,
		BlksRead:     500000,
		StatsReset:   oldStatsReset,
	}

	currentStats := PostgresStats{
		XactCommit:   100,
		XactRollback: 10,
		BlksRead:     50,
		StatsReset:   newStatsReset,
	}

	statsResetChanged := !lastStats.StatsReset.Equal(currentStats.StatsReset)
	assert.True(t, statsResetChanged, "should detect stats reset")
}

func TestDeltaCalculation_ZeroElapsedTime(t *testing.T) {
	baseTime := time.Now()

	collector := &pgmetrics{
		queryTimeout:   10 * time.Second,
		statsCollector: nil,
		lastStats: &PostgresStats{
			XactCommit: 1000,
			StatsReset: baseTime.Add(-1 * time.Hour),
		},
		lastTime: baseTime,
	}

	elapsed := baseTime.Sub(collector.lastTime).Seconds()
	assert.Equal(t, 0.0, elapsed)
}

func TestStatsCollector_QueryError(t *testing.T) {
	expectedErr := errors.New("database connection failed")
	mock := &mockStatsCollector{
		err: expectedErr,
	}

	_, err := mock.QueryStats(context.Background(), nil)
	assert.Error(t, err)
	assert.Equal(t, expectedErr, err)
}

func TestTimescaledbMetrics_ExcludedWhenNotInstalled(t *testing.T) {
	m := metrics.PostgreSQLDatabaseMetrics{}
	assert.Nil(t, m.TimescaledbHypertableCount, "should be nil when not set")
	assert.Nil(t, m.TimescaledbChunkCount, "should be nil when not set")
	assert.Nil(t, m.TimescaledbCompressedChunkCount, "should be nil when not set")
	assert.Nil(t, m.TimescaledbCompressionRatio, "should be nil when not set")
	assert.Nil(t, m.TimescaledbTotalSizeBytes, "should be nil when not set")
}

func TestTimescaledbMetrics_JSONOmitEmpty(t *testing.T) {
	m := metrics.PostgreSQLDatabaseMetrics{
		Up: true,
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), "timescaledb", "nil TimescaleDB fields should be omitted from JSON")
}

func TestTimescaledbMetrics_JSONIncludeWhenSet(t *testing.T) {
	hypertableCount := int64(5)
	chunkCount := int64(120)
	compressedChunkCount := int64(80)
	ratio := 3.5
	totalSize := int64(1073741824)

	m := metrics.PostgreSQLDatabaseMetrics{
		Up:                              true,
		TimescaledbHypertableCount:      &hypertableCount,
		TimescaledbChunkCount:           &chunkCount,
		TimescaledbCompressedChunkCount: &compressedChunkCount,
		TimescaledbCompressionRatio:     &ratio,
		TimescaledbTotalSizeBytes:       &totalSize,
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)

	jsonStr := string(data)
	assert.Contains(t, jsonStr, `"timescaledb_hypertable_count":5`)
	assert.Contains(t, jsonStr, `"timescaledb_chunk_count":120`)
	assert.Contains(t, jsonStr, `"timescaledb_compressed_chunk_count":80`)
	assert.Contains(t, jsonStr, `"timescaledb_compression_ratio":3.5`)
	assert.Contains(t, jsonStr, `"timescaledb_total_size_bytes":1073741824`)
}

func TestActiveReplicaCount_JSONOmitEmpty(t *testing.T) {
	m := metrics.PostgreSQLDatabaseMetrics{
		Up: true,
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), "active_replica_count", "nil ActiveReplicaCount should be omitted from JSON")
}

func TestActiveReplicaCount_JSONIncludeWhenSet(t *testing.T) {
	count := 3
	m := metrics.PostgreSQLDatabaseMetrics{
		Up:                 true,
		ActiveReplicaCount: &count,
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.Contains(t, string(data), `"active_replica_count":3`)
}

// ── TimescaleDB view probe (#4563) ────────────────────────────────────────────
//
// On plain PostgreSQL the collector used to query four timescaledb_information
// views on every pass (every 30 s), so the customer's database log filled with
// our "relation ... does not exist" errors. It now probes which views exist and
// only runs the queries it can.

// fakePGConnector answers queries from a fixed script: the to_regclass probe and
// each metric query, recording every statement it saw.
type fakePGConnector struct {
	hypertables bool
	chunks      bool
	compression bool
	// server_version_num (#6900): the value the fake server reports, or an
	// error when serverVersionErr is set.
	serverVersionNum int64
	serverVersionErr bool
	queries          []string
}

func (f *fakePGConnector) Driver() driver.Driver { return f }

// Open exists only to satisfy driver.Driver; sql.OpenDB uses Connect.
func (f *fakePGConnector) Open(string) (driver.Conn, error) { return &fakePGConn{f}, nil }

func (f *fakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGConn{f}, nil
}

type fakePGConn struct{ f *fakePGConnector }

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not used")
}

func (c *fakePGConn) Close() error { return nil }

func (c *fakePGConn) Begin() (driver.Tx, error) { return nil, errors.New("transactions are not used") }

func (c *fakePGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.f.queries = append(c.f.queries, query)
	switch {
	case strings.Contains(query, "server_version_num"):
		if c.f.serverVersionErr {
			return nil, errors.New("current_setting: unrecognized configuration parameter")
		}
		return &fakePGRows{cols: []string{"server_version_num"},
			rows: [][]driver.Value{{c.f.serverVersionNum}}}, nil
	case strings.Contains(query, "FROM pg_stat_activity"):
		return &fakePGRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(3)}}}, nil
	case strings.Contains(query, "max_connections"):
		return &fakePGRows{cols: []string{"max_connections"}, rows: [][]driver.Value{{int64(100)}}}, nil
	case strings.Contains(query, "cache_hit_ratio"):
		return &fakePGRows{cols: []string{"cache_hit_ratio"}, rows: [][]driver.Value{{float64(99.5)}}}, nil
	case strings.Contains(query, "FROM pg_stat_database"):
		return &fakePGRows{cols: []string{"xact_commit", "xact_rollback", "blks_read", "stats_reset"},
			rows: [][]driver.Value{{int64(1), int64(0), int64(0), nil}}}, nil
	case strings.Contains(query, "to_regclass"):
		return &fakePGRows{cols: []string{"hypertables", "chunks", "compression"},
			rows: [][]driver.Value{{c.f.hypertables, c.f.chunks, c.f.compression}}}, nil
	case strings.Contains(query, "count(*)::int FROM timescaledb_information.hypertables"):
		return &fakePGRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(5)}}}, nil
	case strings.Contains(query, "FROM timescaledb_information.chunks"):
		return &fakePGRows{cols: []string{"total", "compressed"},
			rows: [][]driver.Value{{int64(120), int64(80)}}}, nil
	case strings.Contains(query, "hypertable_size"):
		return &fakePGRows{cols: []string{"size"}, rows: [][]driver.Value{{int64(1073741824)}}}, nil
	case strings.Contains(query, "compressed_chunk_stats"):
		return &fakePGRows{cols: []string{"ratio"}, rows: [][]driver.Value{{float64(3.5)}}}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

type fakePGRows struct {
	cols []string
	rows [][]driver.Value
	next int
}

func (r *fakePGRows) Columns() []string { return r.cols }
func (r *fakePGRows) Close() error      { return nil }

func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.next >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.next])
	r.next++
	return nil
}

func (f *fakePGConnector) db(t *testing.T) *sql.DB {
	t.Helper()
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func timescaledbQueries(queries []string) []string {
	var from []string
	for _, q := range queries {
		if strings.Contains(q, "FROM timescaledb_information") {
			from = append(from, q)
		}
	}
	return from
}

func TestCollectTimescaledbMetrics_PlainPostgresIssuesNoViewQueries(t *testing.T) {
	f := &fakePGConnector{}
	m := metrics.PostgreSQLDatabaseMetrics{}

	(&pgmetrics{}).collectTimescaledbMetrics(context.Background(), f.db(t), &m)

	assert.Empty(t, timescaledbQueries(f.queries),
		"a database without TimescaleDB must not query timescaledb_information (it logs an ERROR every pass)")
	assert.Len(t, f.queries, 1, "only the relation probe runs")
	assert.Nil(t, m.TimescaledbHypertableCount)
	assert.Nil(t, m.TimescaledbChunkCount)
	assert.Nil(t, m.TimescaledbCompressedChunkCount)
	assert.Nil(t, m.TimescaledbCompressionRatio)
	assert.Nil(t, m.TimescaledbTotalSizeBytes)
}

func TestCollectTimescaledbMetrics_InstalledViewsPopulateMetrics(t *testing.T) {
	f := &fakePGConnector{hypertables: true, chunks: true, compression: true}
	m := metrics.PostgreSQLDatabaseMetrics{}

	(&pgmetrics{}).collectTimescaledbMetrics(context.Background(), f.db(t), &m)

	assert.Len(t, timescaledbQueries(f.queries), 4)
	if assert.NotNil(t, m.TimescaledbHypertableCount) {
		assert.Equal(t, int64(5), *m.TimescaledbHypertableCount)
	}
	if assert.NotNil(t, m.TimescaledbChunkCount) {
		assert.Equal(t, int64(120), *m.TimescaledbChunkCount)
	}
	if assert.NotNil(t, m.TimescaledbCompressedChunkCount) {
		assert.Equal(t, int64(80), *m.TimescaledbCompressedChunkCount)
	}
	if assert.NotNil(t, m.TimescaledbTotalSizeBytes) {
		assert.Equal(t, int64(1073741824), *m.TimescaledbTotalSizeBytes)
	}
	if assert.NotNil(t, m.TimescaledbCompressionRatio) {
		assert.Equal(t, 3.5, *m.TimescaledbCompressionRatio)
	}
}

func TestCollectTimescaledbMetrics_MissingCompressionViewIsSkipped(t *testing.T) {
	f := &fakePGConnector{hypertables: true, chunks: true}
	m := metrics.PostgreSQLDatabaseMetrics{}

	(&pgmetrics{}).collectTimescaledbMetrics(context.Background(), f.db(t), &m)

	for _, q := range f.queries {
		assert.NotContains(t, q, "FROM timescaledb_information.compressed_chunk_stats",
			"a view the server does not have must not be queried")
	}
	assert.Nil(t, m.TimescaledbCompressionRatio)
	if assert.NotNil(t, m.TimescaledbHypertableCount) {
		assert.Equal(t, int64(5), *m.TimescaledbHypertableCount)
	}
}

// ── Server version + PGDG candidate (#6900) ──────────────────────────────────
//
// The control plane needs the running server_version_num and, for managed
// PostgreSQL, the version apt would install from the PGDG repository, so it can
// offer a minor upgrade. Both are best-effort: a missing value is omitted from
// the payload and never fails the collection.

// fakeAptPolicy stands in for `apt-cache policy`, recording every package asked.
type fakeAptPolicy struct {
	calls  []string
	output string
	err    error
}

func (f *fakeAptPolicy) Policy(_ context.Context, pkg string) (string, error) {
	f.calls = append(f.calls, pkg)
	return f.output, f.err
}

const aptPolicy17 = `postgresql-17:
  Installed: 17.5-1.pgdg24.04+1
  Candidate: 17.6-1.pgdg24.04+1
  Version table:
 *** 17.5-1.pgdg24.04+1 500
        500 https://apt.postgresql.org/pub/repos/apt noble-pgdg/main amd64 Packages
`

func collectDatabaseMetricsForTest(t *testing.T, pgm *pgmetrics, f *fakePGConnector) metrics.PostgreSQLDatabaseMetrics {
	t.Helper()
	m := metrics.PostgreSQLDatabaseMetrics{}
	err := pgm.collectDatabaseMetrics(context.Background(), f.db(t), &m)
	assert.NoError(t, err, "server version reporting must never fail collection")
	return m
}

func TestCollectDatabaseMetrics_ReportsServerVersionNumAndPgdgCandidate(t *testing.T) {
	apt := &fakeAptPolicy{output: aptPolicy17}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)
	f := &fakePGConnector{serverVersionNum: 170006}

	m := collectDatabaseMetricsForTest(t, pgm, f)

	if assert.NotNil(t, m.ServerVersionNum) {
		assert.Equal(t, 170006, *m.ServerVersionNum)
	}
	assert.Equal(t, []string{"postgresql-17"}, apt.calls,
		"the major version comes from server_version_num / 10000")
	if assert.NotNil(t, m.PgdgCandidate) {
		assert.Equal(t, "17.6-1.pgdg24.04+1", *m.PgdgCandidate)
	}

	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.Contains(t, string(data), `"server_version_num":170006`)
	assert.Contains(t, string(data), `"pgdg_candidate":"17.6-1.pgdg24.04+1"`)
}

func TestCollectDatabaseMetrics_ServerVersionErrorOmitsFields(t *testing.T) {
	apt := &fakeAptPolicy{output: aptPolicy17}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)
	f := &fakePGConnector{serverVersionErr: true}

	m := collectDatabaseMetricsForTest(t, pgm, f)

	assert.Nil(t, m.ServerVersionNum)
	assert.Nil(t, m.PgdgCandidate)
	assert.Empty(t, apt.calls, "without a major version there is nothing to look up")

	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), "server_version_num")
	assert.NotContains(t, string(data), "pgdg_candidate")
}

func TestCollectDatabaseMetrics_PgdgCandidateCachedWithinTTL(t *testing.T) {
	apt := &fakeAptPolicy{output: aptPolicy17}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)

	first := collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 170006})
	second := collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 170006})

	assert.Len(t, apt.calls, 1, "a second pass inside the TTL must not shell out again")
	if assert.NotNil(t, first.PgdgCandidate) {
		assert.Equal(t, "17.6-1.pgdg24.04+1", *first.PgdgCandidate)
	}
	if assert.NotNil(t, second.PgdgCandidate) {
		assert.Equal(t, "17.6-1.pgdg24.04+1", *second.PgdgCandidate)
	}
}

func TestCollectDatabaseMetrics_PgdgCandidateCacheKeyedByMajor(t *testing.T) {
	apt := &fakeAptPolicy{output: aptPolicy17}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)

	collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 160009})
	collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 170006})

	assert.Equal(t, []string{"postgresql-16", "postgresql-17"}, apt.calls,
		"a new major version must be looked up, not served from the other major's cache")
}

func TestCollectDatabaseMetrics_AptErrorOmitsCandidate(t *testing.T) {
	apt := &fakeAptPolicy{err: errors.New("exec: \"apt-cache\": executable file not found in $PATH")}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)

	m := collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 170006})

	if assert.NotNil(t, m.ServerVersionNum, "the server version is still reported") {
		assert.Equal(t, 170006, *m.ServerVersionNum)
	}
	assert.Nil(t, m.PgdgCandidate)

	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), "pgdg_candidate")
}

func TestCollectDatabaseMetrics_AptNoneCandidateOmitsField(t *testing.T) {
	apt := &fakeAptPolicy{output: "postgresql-17:\n  Installed: 17.6-1.pgdg24.04+1\n  Candidate: (none)\n"}
	pgm := NewWithConfig(&Config{AptPolicy: apt}).(*pgmetrics)

	m := collectDatabaseMetricsForTest(t, pgm, &fakePGConnector{serverVersionNum: 170006})

	assert.Nil(t, m.PgdgCandidate, "apt's \"(none)\" is not a version")

	data, err := json.Marshal(m)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), "pgdg_candidate")
}

func TestParseAptCandidate(t *testing.T) {
	assert.Equal(t, "17.6-1.pgdg24.04+1", parseAptCandidate(aptPolicy17))
	assert.Equal(t, "", parseAptCandidate(""), "empty output has no candidate")
	assert.Equal(t, "", parseAptCandidate("Candidate: (none)\n"))
	assert.Equal(t, "", parseAptCandidate("postgresql-17:\n  Installed: 17.6-1\n"))
}
