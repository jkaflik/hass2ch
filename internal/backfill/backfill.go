package backfill

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"

	"github.com/jkaflik/hass2ch/internal/ingestion"
	"github.com/jkaflik/hass2ch/pkg/clickhouse"
	"github.com/jkaflik/hass2ch/pkg/clickhouse/format"
)

const progressTableName = "hass2ch_backfill_progress"

var databaseNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Options configures a recorder-to-ClickHouse backfill run.
type Options struct {
	RecorderURL string
	Database    string
	From        time.Time
	To          time.Time
	Window      time.Duration
	BatchSize   int
	DryRun      bool
	RunID       string
	MaxWindows  int
}

type window struct {
	StartMs int64
	EndMs   int64
}

type progressKey struct {
	StartMs int64
	EndMs   int64
	Table   string
}

type progressRow struct {
	RunID       string `json:"run_id"`
	WindowStart string `json:"window_start"`
	WindowEnd   string `json:"window_end"`
	Table       string `json:"table_name"`
	Rows        uint64 `json:"rows"`
	CompletedAt string `json:"completed_at"`
}

// Run backfills missing ClickHouse rows from the Home Assistant recorder in PostgreSQL.
func Run(ctx context.Context, ch *clickhouse.Client, opts Options) error {
	if opts.RecorderURL == "" {
		return fmt.Errorf("recorder URL is required (use --recorder-url or RECORDER_DB_URL)")
	}
	if !databaseNamePattern.MatchString(opts.Database) {
		return fmt.Errorf("invalid ClickHouse database name: %q", opts.Database)
	}
	if opts.From.IsZero() || opts.To.IsZero() {
		return fmt.Errorf("--from and --to are required")
	}
	if !opts.From.Before(opts.To) {
		return fmt.Errorf("--from must be before --to")
	}
	if opts.Window <= 0 {
		return fmt.Errorf("--window must be positive")
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 50000
	}

	log.Info().
		Str("database", opts.Database).
		Time("from_hint", opts.From).
		Time("to_hint", opts.To).
		Dur("window", opts.Window).
		Int("batch_size", opts.BatchSize).
		Bool("dry_run", opts.DryRun).
		Msg("Starting Home Assistant recorder backfill")

	tables, err := listStateTables(ctx, ch, opts.Database)
	if err != nil {
		return err
	}
	if len(tables) == 0 {
		return fmt.Errorf("no tables found in %s", opts.Database)
	}

	lastBeforeMs, firstAfterMs, err := detectGap(ctx, ch, opts.Database, tables, opts.From, opts.To)
	if err != nil {
		return err
	}
	log.Info().
		Str("last_before", formatEpochMillis(lastBeforeMs)).
		Str("first_after", formatEpochMillis(firstAfterMs)).
		Msg("Detected ClickHouse gap boundaries")

	windows := buildWindows(lastBeforeMs+1, firstAfterMs, opts.Window.Milliseconds())
	if len(windows) == 0 {
		return fmt.Errorf("no missing window between %s and %s", formatEpochMillis(lastBeforeMs), formatEpochMillis(firstAfterMs))
	}
	if opts.MaxWindows > 0 && opts.MaxWindows < len(windows) {
		windows = windows[:opts.MaxWindows]
	}

	if opts.RunID == "" {
		opts.RunID = fmt.Sprintf("backfill-%d-%d-%d", lastBeforeMs+1, firstAfterMs, opts.Window.Milliseconds())
	}

	existingInGap, err := countRowsInInterval(ctx, ch, opts.Database, tables, lastBeforeMs+1, firstAfterMs)
	if err != nil {
		return err
	}
	if existingInGap > 0 {
		log.Warn().Uint64("rows", existingInGap).Msg("ClickHouse already has rows inside the gap interval (possibly from a resumed backfill)")
	}

	var progress map[progressKey]bool
	if !opts.DryRun {
		if err := ensureProgressTable(ctx, ch, opts.Database); err != nil {
			return err
		}
		progress, err = loadProgress(ctx, ch, opts.Database, opts.RunID)
		if err != nil {
			return err
		}
		if existingInGap > 0 && len(progress) == 0 {
			return fmt.Errorf(
				"ClickHouse already contains %d rows inside %s..%s and no backfill progress exists for run %q; adjust --from/--to to select the actual gap",
				existingInGap, formatEpochMillis(lastBeforeMs+1), formatEpochMillis(firstAfterMs), opts.RunID,
			)
		}
		log.Info().
			Str("run_id", opts.RunID).
			Int("completed_tables", len(progress)).
			Int("windows", len(windows)).
			Msg("Loaded backfill progress")
	} else if existingInGap > 0 {
		log.Warn().Uint64("rows", existingInGap).Msg("Dry-run: rows already exist in the gap interval")
	}

	conn, err := pgx.Connect(ctx, opts.RecorderURL)
	if err != nil {
		return fmt.Errorf("connect to recorder database: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	totals := make(map[string]uint64)
	skippedReasons := make(map[string]uint64)
	fixedOldStates := uint64(0)
	completedTables := make(map[string]bool)

	for idx, w := range windows {
		if err := ctx.Err(); err != nil {
			return err
		}

		valuesByTable := make(map[string][]any)
		windowRows := uint64(0)
		start := time.Now()

		if err := loadRecorderWindow(ctx, conn, w, opts, progress, totals, skippedReasons, &fixedOldStates, &windowRows, valuesByTable); err != nil {
			return err
		}

		if !opts.DryRun {
			names := make([]string, 0, len(valuesByTable))
			for table := range valuesByTable {
				names = append(names, table)
			}
			sort.Strings(names)

			for _, table := range names {
				values := valuesByTable[table]
				if len(values) == 0 {
					continue
				}

				if !completedTables[table] {
					if err := ingestion.EnsureStateChangeTable(ctx, ch, opts.Database, table); err != nil {
						return fmt.Errorf("ensure table %s: %w", table, err)
					}
					completedTables[table] = true
				}

				if err := insertValues(ctx, ch, opts.Database, table, values, opts.BatchSize); err != nil {
					return err
				}
				if err := recordProgress(ctx, ch, opts.Database, opts.RunID, w, table, uint64(len(values))); err != nil {
					return err
				}
				totals[table] += uint64(len(values))
			}
		}

		log.Info().
			Int("window", idx+1).
			Int("windows_total", len(windows)).
			Str("window_start", formatEpochMillis(w.StartMs)).
			Str("window_end", formatEpochMillis(w.EndMs)).
			Uint64("rows", windowRows).
			Uint64("fixed_old_states", fixedOldStates).
			Dur("duration", time.Since(start)).
			Msg("Processed backfill window")
	}

	logSummary(opts, totals, skippedReasons, fixedOldStates)
	return nil
}

//nolint:gocyclo
func loadRecorderWindow(
	ctx context.Context,
	conn *pgx.Conn,
	w window,
	opts Options,
	progress map[progressKey]bool,
	totals map[string]uint64,
	skippedReasons map[string]uint64,
	fixedOldStates *uint64,
	windowRows *uint64,
	valuesByTable map[string][]any,
) error {
	startSec := float64(w.StartMs) / 1000.0
	endSec := float64(w.EndMs) / 1000.0

	rows, err := conn.Query(ctx, recorderQuery, startSec, endSec)
	if err != nil {
		return fmt.Errorf("query recorder window %s..%s: %w", formatEpochMillis(w.StartMs), formatEpochMillis(w.EndMs), err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			stateID         int64
			entityID        *string
			state           *string
			oldState        *string
			lastChangedTS   *float64
			lastUpdatedTS   float64
			lastReportedTS  *float64
			contextID       []byte
			contextUserID   []byte
			contextParentID []byte
			sharedAttrs     *string
		)

		if err := rows.Scan(
			&stateID,
			&entityID,
			&state,
			&oldState,
			&lastChangedTS,
			&lastUpdatedTS,
			&lastReportedTS,
			&contextID,
			&contextUserID,
			&contextParentID,
			&sharedAttrs,
		); err != nil {
			return fmt.Errorf("scan recorder row in window %s..%s: %w", formatEpochMillis(w.StartMs), formatEpochMillis(w.EndMs), err)
		}

		if state == nil {
			skippedReasons["missing_new_state"]++
			continue
		}
		entityIDValue := ""
		if entityID != nil {
			entityIDValue = *entityID
		}

		row := recorderRow{
			StateID:          stateID,
			EntityID:         entityIDValue,
			State:            *state,
			OldState:         oldState,
			LastChangedTS:    lastChangedTS,
			LastUpdatedTS:    lastUpdatedTS,
			LastReportedTS:   lastReportedTS,
			ContextID:        contextID,
			ContextUserID:    contextUserID,
			ContextParentID:  contextParentID,
			SharedAttributes: sharedAttrs,
		}

		table, change, skipReason, fixedOld := convertRecorderRow(row)
		if skipReason != skipNone {
			skippedReasons[skipReason]++
			continue
		}
		if fixedOld {
			*fixedOldStates++
		}

		if opts.DryRun {
			totals[table]++
			*windowRows++
			continue
		}

		key := progressKey{StartMs: w.StartMs, EndMs: w.EndMs, Table: table}
		if progress[key] {
			continue
		}

		valuesByTable[table] = append(valuesByTable[table], change)
		*windowRows++
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate recorder rows in window %s..%s: %w", formatEpochMillis(w.StartMs), formatEpochMillis(w.EndMs), err)
	}

	return nil
}

const recorderQuery = `
SELECT
    s.state_id,
    sm.entity_id,
    s.state,
    os.state AS old_state,
    s.last_changed_ts,
    s.last_updated_ts,
    s.last_reported_ts,
    s.context_id_bin,
    s.context_user_id_bin,
    s.context_parent_id_bin,
    sa.shared_attrs
FROM states s
JOIN states_meta sm ON sm.metadata_id = s.metadata_id
LEFT JOIN states os ON os.state_id = s.old_state_id
LEFT JOIN state_attributes sa ON sa.attributes_id = s.attributes_id
WHERE s.last_updated_ts >= $1 AND s.last_updated_ts < $2
`

func listStateTables(ctx context.Context, ch *clickhouse.Client, database string) ([]string, error) {
	query := fmt.Sprintf(
		"SELECT name FROM system.tables WHERE database = %s AND name NOT LIKE 'hass2ch_%%' ORDER BY name FORMAT TabSeparated",
		sqlString(database),
	)
	out, err := ch.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list ClickHouse tables: %w", err)
	}
	var tables []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			tables = append(tables, line)
		}
	}
	return tables, nil
}

func detectGap(ctx context.Context, ch *clickhouse.Client, database string, tables []string, from, to time.Time) (int64, int64, error) {
	fromLiteral := formatClickHouseTime(from)
	toLiteral := formatClickHouseTime(to)

	parts := make([]string, 0, len(tables))
	for _, table := range tables {
		parts = append(parts, fmt.Sprintf(
			"SELECT '%s' AS tbl, countIf(last_updated < toDateTime64('%s', 3, 'UTC')) AS before_count, "+
				"toInt64(toUnixTimestamp64Milli(maxIf(last_updated, last_updated < toDateTime64('%s', 3, 'UTC')))) AS before_ms, "+
				"countIf(last_updated > toDateTime64('%s', 3, 'UTC')) AS after_count, "+
				"toInt64(toUnixTimestamp64Milli(minIf(last_updated, last_updated > toDateTime64('%s', 3, 'UTC')))) AS after_ms "+
				"FROM %s.%s",
			table, fromLiteral, fromLiteral, toLiteral, toLiteral, database, table,
		))
	}

	query := strings.Join(parts, "\nUNION ALL\n") + "\nFORMAT TabSeparated"
	out, err := ch.Query(ctx, query)
	if err != nil {
		return 0, 0, fmt.Errorf("detect gap boundaries: %w", err)
	}

	var lastBefore, firstAfter int64
	foundBefore := false
	foundAfter := false

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			return 0, 0, fmt.Errorf("unexpected gap boundary row: %q", line)
		}

		beforeCount, err := parseInt64(fields[1])
		if err != nil {
			return 0, 0, fmt.Errorf("parse before_count: %w", err)
		}
		if beforeCount > 0 {
			beforeMs, err := parseInt64(fields[2])
			if err != nil {
				return 0, 0, fmt.Errorf("parse before_ms: %w", err)
			}
			if !foundBefore || beforeMs > lastBefore {
				lastBefore = beforeMs
				foundBefore = true
			}
		}

		afterCount, err := parseInt64(fields[3])
		if err != nil {
			return 0, 0, fmt.Errorf("parse after_count: %w", err)
		}
		if afterCount > 0 {
			afterMs, err := parseInt64(fields[4])
			if err != nil {
				return 0, 0, fmt.Errorf("parse after_ms: %w", err)
			}
			if !foundAfter || afterMs < firstAfter {
				firstAfter = afterMs
				foundAfter = true
			}
		}
	}

	if !foundBefore || !foundAfter {
		return 0, 0, fmt.Errorf("could not detect gap boundaries for the given --from/--to hints")
	}
	if lastBefore >= firstAfter {
		return 0, 0, fmt.Errorf("invalid detected gap: last before %s >= first after %s", formatEpochMillis(lastBefore), formatEpochMillis(firstAfter))
	}

	return lastBefore, firstAfter, nil
}

func countRowsInInterval(ctx context.Context, ch *clickhouse.Client, database string, tables []string, startMs, endMs int64) (uint64, error) {
	startLiteral := formatEpochMillis(startMs)
	endLiteral := formatEpochMillis(endMs)

	parts := make([]string, 0, len(tables))
	for _, table := range tables {
		parts = append(parts, fmt.Sprintf(
			"SELECT countIf(last_updated > toDateTime64('%s', 3, 'UTC') AND last_updated < toDateTime64('%s', 3, 'UTC')) AS c FROM %s.%s",
			startLiteral, endLiteral, database, table,
		))
	}
	query := "SELECT sum(c) FROM (\n" + strings.Join(parts, "\nUNION ALL\n") + "\n) FORMAT TabSeparated"
	out, err := ch.Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("count existing rows in gap: %w", err)
	}
	out = strings.TrimSpace(out)
	if out == "" || out == "0" || out == "\\N" {
		return 0, nil
	}
	value, err := parseInt64(out)
	if err != nil {
		return 0, fmt.Errorf("parse existing rows count %q: %w", out, err)
	}
	if value < 0 {
		return 0, nil
	}
	return uint64(value), nil
}

func buildWindows(startMs, endMs int64, windowMs int64) []window {
	if windowMs <= 0 {
		windowMs = int64((time.Hour).Milliseconds())
	}
	var windows []window
	for start := startMs; start < endMs; start += windowMs {
		end := start + windowMs
		if end > endMs {
			end = endMs
		}
		windows = append(windows, window{StartMs: start, EndMs: end})
	}
	return windows
}

func ensureProgressTable(ctx context.Context, ch *clickhouse.Client, database string) error {
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
    run_id LowCardinality(String),
    window_start DateTime64(3, 'UTC'),
    window_end DateTime64(3, 'UTC'),
    table_name LowCardinality(String),
    rows UInt64,
    completed_at DateTime64(3, 'UTC')
) ENGINE = MergeTree()
ORDER BY (run_id, window_start, table_name)`, database, progressTableName)
	if err := ch.Execute(ctx, query, nil); err != nil {
		return fmt.Errorf("create backfill progress table: %w", err)
	}
	return nil
}

func loadProgress(ctx context.Context, ch *clickhouse.Client, database, runID string) (map[progressKey]bool, error) {
	query := fmt.Sprintf(
		"SELECT toUnixTimestamp64Milli(window_start), toUnixTimestamp64Milli(window_end), table_name "+
			"FROM %s.%s WHERE run_id = %s FORMAT TabSeparated",
		database, progressTableName, sqlString(runID),
	)
	out, err := ch.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("load backfill progress: %w", err)
	}

	progress := make(map[progressKey]bool)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			continue
		}
		startMs, err := parseInt64(fields[0])
		if err != nil {
			return nil, fmt.Errorf("parse progress window start: %w", err)
		}
		endMs, err := parseInt64(fields[1])
		if err != nil {
			return nil, fmt.Errorf("parse progress window end: %w", err)
		}
		progress[progressKey{StartMs: startMs, EndMs: endMs, Table: fields[2]}] = true
	}
	return progress, nil
}

func recordProgress(ctx context.Context, ch *clickhouse.Client, database, runID string, w window, table string, rows uint64) error {
	now := time.Now().UTC()
	row := progressRow{
		RunID:       runID,
		WindowStart: time.UnixMilli(w.StartMs).UTC().Format("2006-01-02 15:04:05.000"),
		WindowEnd:   time.UnixMilli(w.EndMs).UTC().Format("2006-01-02 15:04:05.000"),
		Table:       table,
		Rows:        rows,
		CompletedAt: now.Format("2006-01-02 15:04:05.000"),
	}

	reader := format.NewJSONEachRowReader([]any{row})
	query := fmt.Sprintf("INSERT INTO %s.%s FORMAT JSONEachRow", database, progressTableName)
	if err := ch.Execute(ctx, query, reader); err != nil {
		return fmt.Errorf("record backfill progress for %s: %w", table, err)
	}
	return nil
}

func insertValues(ctx context.Context, ch *clickhouse.Client, database, table string, values []any, batchSize int) error {
	for start := 0; start < len(values); start += batchSize {
		end := start + batchSize
		if end > len(values) {
			end = len(values)
		}
		chunk := make([]any, end-start)
		copy(chunk, values[start:end])

		reader := format.NewJSONEachRowReader(chunk)
		query := fmt.Sprintf("INSERT INTO %s.%s FORMAT JSONEachRow", database, table)
		if err := ch.Execute(ctx, query, reader); err != nil {
			return fmt.Errorf("insert %s rows [%d:%d]: %w", table, start, end, err)
		}
	}
	return nil
}

func logSummary(opts Options, totals map[string]uint64, skippedReasons map[string]uint64, fixedOldStates uint64) {
	names := make([]string, 0, len(totals))
	var total uint64
	for table, count := range totals {
		names = append(names, table)
		total += count
	}
	sort.Strings(names)

	for _, table := range names {
		log.Info().
			Str("table", table).
			Uint64("rows", totals[table]).
			Msg("Backfill table summary")
	}

	for reason, count := range skippedReasons {
		log.Warn().Str("reason", reason).Uint64("rows", count).Msg("Skipped recorder rows summary")
	}

	log.Info().
		Bool("dry_run", opts.DryRun).
		Str("run_id", opts.RunID).
		Uint64("rows", total).
		Uint64("fixed_old_states", fixedOldStates).
		Msg("Backfill complete")
}

func parseInt64(value string) (int64, error) {
	var result int64
	_, err := fmt.Sscanf(strings.TrimSpace(value), "%d", &result)
	return result, err
}

func sqlString(value string) string {
	encoded, _ := json.Marshal(value)
	return "'" + strings.ReplaceAll(strings.Trim(string(encoded), `"`), "'", "''") + "'"
}
