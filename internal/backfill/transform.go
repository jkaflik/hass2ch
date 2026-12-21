package backfill

import (
	"encoding/json"
	"math"
	"time"

	"github.com/jkaflik/hass2ch/hass"
	"github.com/jkaflik/hass2ch/internal/ingestion"
)

// recorderRow is a single state_changed record reconstructed from the Home
// Assistant recorder PostgreSQL schema.
type recorderRow struct {
	StateID          int64
	EntityID         string
	State            string
	OldState         *string
	LastChangedTS    *float64
	LastUpdatedTS    float64
	LastReportedTS   *float64
	ContextID        []byte
	ContextUserID    []byte
	ContextParentID  []byte
	SharedAttributes *string
}

const skipNone = ""

// convertRecorderRow converts a recorder row into the same StateChange payload
// hass2ch would have produced from the live websocket event.
//
// It mirrors internal/ingestion.resolveStateChangeInput routing and
// normalization. For DateTime-typed tables an unparsable old_state (usually an
// empty value coming from unknown/unavailable) is mapped to the Unix epoch so
// the row remains insertable.
func convertRecorderRow(row recorderRow) (table string, change *ingestion.StateChange, skipReason string, fixedOldState bool) {
	if row.EntityID == "" {
		return "", nil, "missing_entity_id", false
	}
	if row.OldState == nil {
		return "", nil, "missing_old_state", false
	}
	if row.State == hass.UnknownValue || row.State == hass.UnavailableValue || row.State == "" {
		return "", nil, "skipped_new_state", false
	}

	var attrs json.RawMessage
	if row.SharedAttributes == nil || *row.SharedAttributes == "" {
		attrs = json.RawMessage("{}")
	} else if !json.Valid([]byte(*row.SharedAttributes)) {
		return "", nil, "invalid_attributes", false
	} else {
		attrs = json.RawMessage(*row.SharedAttributes)
	}

	if len(row.ContextID) != 0 && len(row.ContextID) != 16 {
		return "", nil, "invalid_context_id", false
	}

	lastUpdated := timeFromEpochFloat(row.LastUpdatedTS)
	lastChanged := lastUpdated
	if row.LastChangedTS != nil {
		lastChanged = timeFromEpochFloat(*row.LastChangedTS)
	}
	lastReported := lastUpdated
	if row.LastReportedTS != nil {
		lastReported = timeFromEpochFloat(*row.LastReportedTS)
	}

	context := hass.EventContext{
		ID: encodeULID(row.ContextID),
	}
	if len(row.ContextUserID) > 0 {
		userID := encodeUUIDHex(row.ContextUserID)
		context.UserID = &userID
	}
	if len(row.ContextParentID) > 0 {
		parentID := encodeULID(row.ContextParentID)
		context.ParentID = &parentID
	}

	oldState := &hass.State{
		EntityID: row.EntityID,
		State:    *row.OldState,
	}
	newState := &hass.State{
		EntityID:     row.EntityID,
		State:        row.State,
		Attributes:   attrs,
		LastChanged:  lastChanged,
		LastUpdated:  lastUpdated,
		LastReported: &lastReported,
		Context:      context,
	}

	table, change, err := ingestion.BuildStateChange(oldState, newState)
	if err != nil {
		return "", nil, "convert_error", false
	}

	if ingestion.StateChangeType(table) == "DateTime" {
		stateStr, ok := change.State.(string)
		if !ok || !validDateTimeString(stateStr) {
			return "", nil, "invalid_datetime_state", false
		}

		oldStateStr, ok := change.OldState.(string)
		if !ok || !validDateTimeString(oldStateStr) {
			change.OldState = "1970-01-01 00:00:00.000"
			fixedOldState = true
		}
	}

	return table, change, skipNone, fixedOldState
}

func timeFromEpochFloat(ts float64) time.Time {
	sec, frac := math.Modf(ts)
	// Home Assistant stores timestamps with microsecond precision.
	nsec := math.Round(frac*1e6) * 1000
	if nsec >= 1e9 {
		sec++
		nsec -= 1e9
	}
	return time.Unix(int64(sec), int64(nsec)).UTC()
}

var dateTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02",
}

func validDateTimeString(value string) bool {
	if value == "" {
		return false
	}
	for _, layout := range dateTimeLayouts {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func formatEpochMillis(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05.000")
}

func formatClickHouseTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000")
}
