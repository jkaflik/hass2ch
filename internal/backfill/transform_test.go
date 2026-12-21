package backfill

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func strPtr(value string) *string {
	return &value
}

func floatPtr(value float64) *float64 {
	return &value
}

func TestEncodeULIDMatchesHomeAssistant(t *testing.T) {
	raw, err := hex.DecodeString("01a2984a0889e39d689cb529d37c62b0")
	require.NoError(t, err)
	require.Equal(t, "01MAC4M249WEEPH75N579QRRNG", encodeULID(raw))
	require.Equal(t, "", encodeULID(raw[:4]))
}

func TestConvertRecorderRowNumericSensor(t *testing.T) {
	contextID, err := hex.DecodeString("01a2984a0889e39d689cb529d37c62b0")
	require.NoError(t, err)
	attrs := `{"friendly_name":"robol TX","state_class":"measurement"}`

	table, change, skip, fixedOld := convertRecorderRow(recorderRow{
		EntityID:         "sensor.robol_tx",
		State:            "0.0144598662207358",
		OldState:         strPtr("0.01"),
		LastUpdatedTS:    1797851318.409384,
		ContextID:        contextID,
		SharedAttributes: &attrs,
	})

	require.Empty(t, skip)
	require.False(t, fixedOld)
	require.Equal(t, "numeric_sensor", table)
	require.NotNil(t, change)
	require.Equal(t, "sensor.robol_tx", change.EntityID)
	require.Equal(t, "0.0144598662207358", change.State)
	require.Equal(t, "0.01", change.OldState)
	require.Equal(t, "2026-12-21T11:08:38.409384Z", change.LastChanged)
	require.Equal(t, change.LastChanged, change.LastUpdated)
	require.Equal(t, change.LastUpdated, change.LastReported)

	rawAttrs, err := json.Marshal(change.Attributes)
	require.NoError(t, err)
	require.JSONEq(t, attrs, string(rawAttrs))

	rawContext, err := json.Marshal(change.Context)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"01MAC4M249WEEPH75N579QRRNG","parent_id":null,"user_id":null}`, string(rawContext))
}

func TestConvertRecorderRowTimestampsAndContext(t *testing.T) {
	userID, err := hex.DecodeString("2b62ca5374df4455a46d86e1db6bf29f")
	require.NoError(t, err)
	contextID, err := hex.DecodeString("01a2984a0889e39d689cb529d37c62b0")
	require.NoError(t, err)
	parentID, err := hex.DecodeString("01a2984a0889e39d689cb529d37c62c0")
	require.NoError(t, err)

	table, change, skip, _ := convertRecorderRow(recorderRow{
		EntityID:        "automation.test",
		State:           "on",
		OldState:        strPtr("off"),
		LastChangedTS:   floatPtr(1797850000.5),
		LastUpdatedTS:   1797851318.409384,
		LastReportedTS:  floatPtr(1797851300.25),
		ContextID:       contextID,
		ContextUserID:   userID,
		ContextParentID: parentID,
	})

	require.Empty(t, skip)
	require.Equal(t, "automation", table)
	require.Equal(t, "2026-12-21T10:46:40.5Z", change.LastChanged)
	require.Equal(t, "2026-12-21T11:08:38.409384Z", change.LastUpdated)
	require.Equal(t, "2026-12-21T11:08:20.25Z", change.LastReported)

	rawContext, err := json.Marshal(change.Context)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"01MAC4M249WEEPH75N579QRRNG","parent_id":"01MAC4M249WEEPH75N579QRRP0","user_id":"2b62ca5374df4455a46d86e1db6bf29f"}`, string(rawContext))
}

func TestConvertRecorderRowRoutingAndNormalization(t *testing.T) {
	table, change, skip, _ := convertRecorderRow(recorderRow{
		EntityID:      "sensor.binary_like",
		State:         "on",
		OldState:      strPtr("unavailable"),
		LastUpdatedTS: 1797851318,
	})
	require.Empty(t, skip)
	require.Equal(t, "binary_sensor", table)
	require.Equal(t, true, change.State)
	require.Equal(t, false, change.OldState)

	table, change, skip, _ = convertRecorderRow(recorderRow{
		EntityID:      "sensor.text",
		State:         "hello",
		OldState:      strPtr("unavailable"),
		LastUpdatedTS: 1797851318,
	})
	require.Empty(t, skip)
	require.Equal(t, "sensor", table)
	require.Equal(t, "hello", change.State)
	require.Equal(t, "", change.OldState)

	table, change, skip, _ = convertRecorderRow(recorderRow{
		EntityID:      "switch.test",
		State:         "off",
		OldState:      strPtr("on"),
		LastUpdatedTS: 1797851318,
	})
	require.Empty(t, skip)
	require.Equal(t, "switch", table)
	require.Equal(t, false, change.State)
	require.Equal(t, true, change.OldState)
}

func TestConvertRecorderRowSkips(t *testing.T) {
	_, _, skip, _ := convertRecorderRow(recorderRow{EntityID: "sensor.a", State: "unavailable", OldState: strPtr("1"), LastUpdatedTS: 1})
	require.Equal(t, "skipped_new_state", skip)

	_, _, skip, _ = convertRecorderRow(recorderRow{EntityID: "sensor.a", State: "1", OldState: nil, LastUpdatedTS: 1})
	require.Equal(t, "missing_old_state", skip)

	badAttrs := "{not-json"
	_, _, skip, _ = convertRecorderRow(recorderRow{EntityID: "sensor.a", State: "1", OldState: strPtr("0"), LastUpdatedTS: 1, SharedAttributes: &badAttrs})
	require.Equal(t, "invalid_attributes", skip)
}

func TestConvertRecorderRowDateTimeTables(t *testing.T) {
	table, change, skip, fixedOld := convertRecorderRow(recorderRow{
		EntityID:      "image.front_door",
		State:         "2026-12-19T07:21:59.317845",
		OldState:      strPtr(""),
		LastUpdatedTS: 1797661319.317845,
	})
	require.Empty(t, skip)
	require.True(t, fixedOld)
	require.Equal(t, "image", table)
	require.Equal(t, "1970-01-01 00:00:00.000", change.OldState)

	_, _, skip, _ = convertRecorderRow(recorderRow{
		EntityID:      "timer.test",
		State:         "active",
		OldState:      strPtr("idle"),
		LastUpdatedTS: 1797661319,
	})
	require.Equal(t, "invalid_datetime_state", skip)
}

func TestTimeFromEpochFloat(t *testing.T) {
	got := timeFromEpochFloat(1797851318.409384)
	require.Equal(t, time.Date(2026, 12, 21, 11, 8, 38, 409384000, time.UTC), got)
}

func TestBuildWindows(t *testing.T) {
	windows := buildWindows(1000, 3500, 1000)
	require.Equal(t, []window{{1000, 2000}, {2000, 3000}, {3000, 3500}}, windows)
}
