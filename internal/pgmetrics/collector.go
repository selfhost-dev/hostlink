// Package pgmetrics collects the metrics for the PostgreSQL
package pgmetrics

import (
	"context"
	"database/sql"
	"fmt"
	"hostlink/domain/credential"
	"hostlink/domain/metrics"
	"os/exec"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

type Collector interface {
	Collect(credential.Credential) (metrics.PostgreSQLDatabaseMetrics, error)
}

type PostgresStats struct {
	XactCommit   int64
	XactRollback int64
	BlksRead     int64
	StatsReset   time.Time // Detects pg_stat_reset() calls or crash recovery
}

type StatsCollector interface {
	QueryStats(ctx context.Context, db *sql.DB) (PostgresStats, error)
}

// AptPolicy reports what apt would install for a package from the package lists
// it already has (the `apt-cache policy <pkg>` output). It is an interface so
// tests never shell out and so the collector stays testable on machines that
// have no apt at all.
type AptPolicy interface {
	Policy(ctx context.Context, pkg string) (string, error)
}

type defaultAptPolicy struct{}

func (d *defaultAptPolicy) Policy(ctx context.Context, pkg string) (string, error) {
	out, err := exec.CommandContext(ctx, "apt-cache", "policy", pkg).Output()
	return string(out), err
}

type Config struct {
	StatsCollector StatsCollector
	AptPolicy      AptPolicy
}

// pgdgCandidateTTL bounds how often the PGDG candidate is re-read. The package
// lists change only when apt updates them, so an hour is plenty. Every result is
// cached for the TTL — including a failure or "no candidate" — so a host without
// the PGDG repository does not run apt-cache on every metrics pass.
const pgdgCandidateTTL = time.Hour

type pgmetrics struct {
	queryTimeout   time.Duration
	statsCollector StatsCollector
	aptPolicy      AptPolicy
	lastStats      *PostgresStats
	lastTime       time.Time

	// PGDG candidate cache, keyed by the server's major version.
	pgdgCandidate      string
	pgdgCandidateMajor int
	pgdgCandidateAt    time.Time
}

func New() Collector {
	return NewWithConfig(nil)
}

func NewWithConfig(cfg *Config) Collector {
	var sc StatsCollector
	if cfg != nil && cfg.StatsCollector != nil {
		sc = cfg.StatsCollector
	} else {
		sc = &defaultStatsCollector{}
	}
	var ap AptPolicy
	if cfg != nil && cfg.AptPolicy != nil {
		ap = cfg.AptPolicy
	} else {
		ap = &defaultAptPolicy{}
	}
	return &pgmetrics{
		queryTimeout:   10 * time.Second,
		statsCollector: sc,
		aptPolicy:      ap,
	}
}

func (pgm *pgmetrics) Collect(cred credential.Credential) (metrics.PostgreSQLDatabaseMetrics, error) {
	password := ""
	if cred.Password != nil {
		password = *cred.Password
	}
	connStr := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		cred.Host, cred.Port, cred.Username, password, cred.Database)

	db, err := sql.Open("postgres", connStr)
	if err != nil {
		return metrics.PostgreSQLDatabaseMetrics{}, fmt.Errorf("failed to connect: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), pgm.queryTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return metrics.PostgreSQLDatabaseMetrics{}, fmt.Errorf("ping failed: %w", err)
	}

	m := metrics.PostgreSQLDatabaseMetrics{}

	// Collect database metrics
	if err := pgm.collectDatabaseMetrics(ctx, db, &m); err != nil {
		return m, fmt.Errorf("database metrics collection failed: %w", err)
	}

	// Collect replication metrics
	if err := pgm.collectReplicationMetrics(ctx, db, &m); err != nil {
		// Non-fatal: replication may not be configured
	}

	// Collect TimescaleDB metrics (best-effort)
	pgm.collectTimescaledbMetrics(ctx, db, &m)

	return m, nil
}

func (pgm *pgmetrics) collectDatabaseMetrics(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) error {
	// Total connections
	connQuery := `
		SELECT COUNT(*)
		FROM pg_stat_activity
		WHERE pid IS NOT NULL;
	`
	if err := db.QueryRowContext(ctx, connQuery).Scan(&m.ConnectionsTotal); err != nil {
		return fmt.Errorf("connections total: %w", err)
	}

	// Max connections
	maxConnQuery := `SELECT setting::int FROM pg_settings WHERE name = 'max_connections';`
	if err := db.QueryRowContext(ctx, maxConnQuery).Scan(&m.MaxConnections); err != nil {
		return fmt.Errorf("max connections: %w", err)
	}

	// Server version and the PGDG apt candidate (best-effort, #6900). Neither
	// failing may fail the pass: the payload simply omits the fields.
	pgm.collectServerVersion(ctx, db, m)

	// Cache hit ratio
	cacheQuery := `
		SELECT
			CASE
				WHEN (sum(blks_hit) + sum(blks_read)) = 0 THEN 100.0
				ELSE ROUND(sum(blks_hit) * 100.0 / (sum(blks_hit) + sum(blks_read)), 2)
			END as cache_hit_ratio
		FROM pg_stat_database;
	`
	if err := db.QueryRowContext(ctx, cacheQuery).Scan(&m.CacheHitRatio); err != nil {
		return fmt.Errorf("cache hit ratio: %w", err)
	}

	// Delta-based rate metrics (TPS, blocks read/sec)
	currentStats, err := pgm.statsCollector.QueryStats(ctx, db)
	if err != nil {
		return fmt.Errorf("stats query: %w", err)
	}

	now := time.Now()

	// First collection or stats reset: store baseline, return zeros
	if pgm.lastStats == nil || !pgm.lastStats.StatsReset.Equal(currentStats.StatsReset) {
		pgm.lastStats = &currentStats
		pgm.lastTime = now
		return nil
	}

	elapsed := now.Sub(pgm.lastTime).Seconds()
	if elapsed <= 0 {
		return nil
	}

	// Calculate deltas
	deltaCommit := currentStats.XactCommit - pgm.lastStats.XactCommit
	deltaRollback := currentStats.XactRollback - pgm.lastStats.XactRollback
	deltaBlksRead := currentStats.BlksRead - pgm.lastStats.BlksRead

	m.TransactionsPerSecond = float64(deltaCommit+deltaRollback) / elapsed
	m.CommittedTxPerSecond = float64(deltaCommit) / elapsed
	m.BlocksReadPerSecond = float64(deltaBlksRead) / elapsed

	// Update baseline
	pgm.lastStats = &currentStats
	pgm.lastTime = now

	return nil
}

// collectServerVersion records the numeric server version and, for the managed
// (host-installed) PostgreSQL path, the PGDG apt candidate for that major.
// Both are best-effort: on any error the field stays nil and is omitted from
// the payload.
func (pgm *pgmetrics) collectServerVersion(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) {
	var num int
	if err := db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&num); err != nil {
		return
	}
	m.ServerVersionNum = &num
	pgm.collectPgdgCandidate(ctx, num/10000, m)
}

// collectPgdgCandidate sets PgdgCandidate to the version apt would install for
// postgresql-<major>, from the PGDG repository the managed images use. The
// lookup is cached for pgdgCandidateTTL, per major version.
func (pgm *pgmetrics) collectPgdgCandidate(ctx context.Context, major int, m *metrics.PostgreSQLDatabaseMetrics) {
	if major <= 0 {
		return
	}

	if pgm.pgdgCandidateAt.IsZero() ||
		pgm.pgdgCandidateMajor != major ||
		time.Since(pgm.pgdgCandidateAt) >= pgdgCandidateTTL {
		policy := pgm.aptPolicy
		if policy == nil {
			policy = &defaultAptPolicy{}
		}

		candidate := ""
		if out, err := policy.Policy(ctx, fmt.Sprintf("postgresql-%d", major)); err == nil {
			candidate = parseAptCandidate(out)
		}

		pgm.pgdgCandidate = candidate
		pgm.pgdgCandidateMajor = major
		pgm.pgdgCandidateAt = time.Now()
	}

	if pgm.pgdgCandidateMajor != major || pgm.pgdgCandidate == "" {
		return
	}
	candidate := pgm.pgdgCandidate
	m.PgdgCandidate = &candidate
}

// parseAptCandidate reads the `Candidate:` version from `apt-cache policy`
// output, returning "" when apt has no candidate ("(none)", unknown package).
func parseAptCandidate(output string) string {
	for _, line := range strings.Split(output, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "Candidate:")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" || value == "(none)" {
			return ""
		}
		return value
	}
	return ""
}

func (pgm *pgmetrics) collectReplicationMetrics(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) error {
	var isReplica bool
	if err := db.QueryRowContext(ctx, `SELECT pg_is_in_recovery()`).Scan(&isReplica); err != nil {
		return fmt.Errorf("pg_is_in_recovery: %w", err)
	}

	if isReplica {
		return pgm.collectReplicaMetrics(ctx, db, m)
	}
	return pgm.collectPrimaryReplicationMetrics(ctx, db, m)
}

func (pgm *pgmetrics) collectReplicaMetrics(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) error {
	var status sql.NullString
	err := db.QueryRowContext(ctx, `SELECT status FROM pg_stat_wal_receiver LIMIT 1`).Scan(&status)
	if err == sql.ErrNoRows {
		connected := false
		m.ReplicationConnected = &connected
	} else if err != nil {
		return fmt.Errorf("pg_stat_wal_receiver: %w", err)
	} else {
		connected := status.Valid && status.String == "streaming"
		m.ReplicationConnected = &connected
	}

	var lag sql.NullInt64
	err = db.QueryRowContext(ctx, `SELECT COALESCE(EXTRACT(EPOCH FROM (now() - pg_last_xact_replay_timestamp())), 0)::integer`).Scan(&lag)
	if err != nil {
		return fmt.Errorf("replay lag: %w", err)
	}
	if lag.Valid {
		m.ReplicationLagSeconds = int(lag.Int64)
	}

	return nil
}

func (pgm *pgmetrics) collectPrimaryReplicationMetrics(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) error {
	var lag sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(EXTRACT(EPOCH FROM replay_lag)), 0)::integer FROM pg_stat_replication`).Scan(&lag)
	if err == sql.ErrNoRows {
		m.ReplicationLagSeconds = 0
		return nil
	}
	if err != nil {
		return fmt.Errorf("primary replay_lag: %w", err)
	}
	if lag.Valid {
		m.ReplicationLagSeconds = int(lag.Int64)
	}

	// Count of replicas actively streaming from this primary. SUM over
	// pg_stat_replication with a state filter: every wal-sender is one
	// downstream replica, so COUNT(*) of streaming senders is the active set.
	var replicaCount int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pg_stat_replication WHERE state = 'streaming'`,
	).Scan(&replicaCount); err != nil {
		return fmt.Errorf("primary replica count: %w", err)
	}
	m.ActiveReplicaCount = &replicaCount

	return nil
}

// timescaledbViews reports which TimescaleDB information views the connected
// database actually has. Plain PostgreSQL has no timescaledb_information schema,
// and querying a missing view writes an ERROR to the server log on every pass;
// at a 30 s cadence that fills the customer's log with our noise and reads as a
// broken database (#4563). One cheap probe replaces four failing queries, and a
// view missing from an older/newer extension is skipped the same way.
func timescaledbViews(ctx context.Context, db *sql.DB) (hypertables, chunks, compression bool) {
	err := db.QueryRowContext(ctx, `
		SELECT to_regclass('timescaledb_information.hypertables') IS NOT NULL,
		       to_regclass('timescaledb_information.chunks') IS NOT NULL,
		       to_regclass('timescaledb_information.compressed_chunk_stats') IS NOT NULL`,
	).Scan(&hypertables, &chunks, &compression)
	if err != nil {
		return false, false, false
	}

	return hypertables, chunks, compression
}

func (pgm *pgmetrics) collectTimescaledbMetrics(ctx context.Context, db *sql.DB, m *metrics.PostgreSQLDatabaseMetrics) {
	// All TimescaleDB queries are best-effort — if the extension is not installed
	// or a view does not exist, the metric stays nil and is omitted from JSON.
	hasHypertables, hasChunks, hasCompression := timescaledbViews(ctx, db)
	if !hasHypertables && !hasChunks && !hasCompression {
		return
	}

	if hasHypertables {
		// Hypertable count
		var hypertableCount sql.NullInt64
		err := db.QueryRowContext(ctx, `SELECT count(*)::int FROM timescaledb_information.hypertables`).Scan(&hypertableCount)
		if err == nil && hypertableCount.Valid {
			m.TimescaledbHypertableCount = &hypertableCount.Int64
		}

		// Total size of all hypertables in bytes
		var totalSize sql.NullInt64
		err = db.QueryRowContext(ctx, `
			SELECT COALESCE(sum(hypertable_size(format('%I.%I', hypertable_schema, hypertable_name))), 0)::bigint
			FROM timescaledb_information.hypertables`).Scan(&totalSize)
		if err == nil && totalSize.Valid {
			m.TimescaledbTotalSizeBytes = &totalSize.Int64
		}
	}

	if hasChunks {
		// Chunk counts (total + compressed)
		chunkQuery := `
			SELECT
				count(*)::int AS total_chunks,
				COALESCE(count(*) FILTER (WHERE compression_status = 'Compressed'), 0)::int AS compressed_chunks
			FROM timescaledb_information.chunks`
		var totalChunks, compressedChunks sql.NullInt64
		err := db.QueryRowContext(ctx, chunkQuery).Scan(&totalChunks, &compressedChunks)
		if err == nil {
			if totalChunks.Valid {
				m.TimescaledbChunkCount = &totalChunks.Int64
			}
			if compressedChunks.Valid {
				m.TimescaledbCompressedChunkCount = &compressedChunks.Int64
			}
		}
	}

	if hasCompression {
		// Compression ratio (before / after bytes across all compressed chunks)
		var ratio sql.NullFloat64
		err := db.QueryRowContext(ctx, `
			SELECT
				CASE
					WHEN SUM(after_compression_total_bytes) > 0
					THEN ROUND(SUM(before_compression_total_bytes)::numeric / SUM(after_compression_total_bytes)::numeric, 2)
					ELSE NULL
				END
			FROM timescaledb_information.compressed_chunk_stats`).Scan(&ratio)
		if err == nil && ratio.Valid {
			m.TimescaledbCompressionRatio = &ratio.Float64
		}
	}
}

type defaultStatsCollector struct{}

func (d *defaultStatsCollector) QueryStats(ctx context.Context, db *sql.DB) (PostgresStats, error) {
	query := `
		SELECT
			COALESCE(SUM(xact_commit), 0) AS xact_commit,
			COALESCE(SUM(xact_rollback), 0) AS xact_rollback,
			COALESCE(SUM(blks_read), 0) AS blks_read,
			MIN(stats_reset) AS stats_reset
		FROM pg_stat_database;
	`
	var stats PostgresStats
	var statsReset sql.NullTime
	err := db.QueryRowContext(ctx, query).Scan(
		&stats.XactCommit,
		&stats.XactRollback,
		&stats.BlksRead,
		&statsReset,
	)
	if err != nil {
		return PostgresStats{}, fmt.Errorf("query stats: %w", err)
	}
	if statsReset.Valid {
		stats.StatsReset = statsReset.Time
	}
	return stats, nil
}
