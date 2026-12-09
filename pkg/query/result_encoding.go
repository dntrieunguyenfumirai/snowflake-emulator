package query

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/nnnkkk7/snowflake-emulator/server/types"
)

// EncodeRowSet renders result rows in the Snowflake JSON result format: every
// value is a string encoded according to its column's rowtype, and NULL is a
// JSON null (nil pointer). Drivers decode these strings by type:
//
//	fixed          decimal digits with the column's scale ("100.50")
//	real           float text
//	boolean        "1" / "0"
//	date           days since 1970-01-01 ("19737")
//	time           seconds since midnight with 9 fractional digits
//	timestamp_ntz  wall-clock seconds since epoch with 9 fractional digits
//	timestamp_ltz  instant as seconds since epoch with 9 fractional digits
//	timestamp_tz   "<epoch seconds> <offset minutes + 1440>"
//	binary         upper-case hex
//	variant/object/array  JSON text
func EncodeRowSet(columns []types.ColumnMetadata, rows [][]interface{}) [][]*string {
	out := make([][]*string, len(rows))
	for i, row := range rows {
		enc := make([]*string, len(row))
		for j, v := range row {
			var meta types.ColumnMetadata
			if j < len(columns) {
				meta = columns[j]
			}
			enc[j] = EncodeValue(meta, v)
		}
		out[i] = enc
	}
	return out
}

// EncodeValue encodes one value for the Snowflake JSON result format.
func EncodeValue(meta types.ColumnMetadata, v interface{}) *string {
	if v == nil {
		return nil
	}
	s := encodeValue(strings.ToLower(meta.Type), meta.Scale, v)
	return &s
}

//nolint:gocyclo // one case per Snowflake type
func encodeValue(sfType string, scale int64, v interface{}) string {
	switch sfType {
	case sfDate:
		if t, ok := v.(time.Time); ok {
			d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			return strconv.FormatInt(floorDiv(d.Unix(), 86400), 10)
		}
	case sfTime:
		if t, ok := v.(time.Time); ok {
			secs := int64(t.Hour()*3600 + t.Minute()*60 + t.Second())
			return fmt.Sprintf("%d.%09d", secs, t.Nanosecond())
		}
	case sfTimestampNTZ:
		if t, ok := v.(time.Time); ok {
			wall := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
			return epochSeconds(wall)
		}
	case sfTimestampLTZ:
		if t, ok := v.(time.Time); ok {
			return epochSeconds(t)
		}
	case sfTimestampTZ:
		if t, ok := v.(time.Time); ok {
			_, offset := t.Zone()
			return fmt.Sprintf("%s %d", epochSeconds(t), offset/60+1440)
		}
	case sfBoolean:
		if b, ok := v.(bool); ok {
			if b {
				return "1"
			}
			return "0"
		}
	case sfBinary:
		if b, ok := v.([]byte); ok {
			return strings.ToUpper(hex.EncodeToString(b))
		}
	case sfVariant, sfObject, sfArray:
		return encodeJSON(v)
	case sfFixed:
		return encodeNumber(v, scale)
	case sfReal:
		return encodeNumber(v, -1)
	}
	return plainString(v)
}

// epochSeconds formats t as "seconds.nanoseconds" since the Unix epoch.
func epochSeconds(t time.Time) string {
	sec := t.Unix()
	nsec := t.Nanosecond()
	if sec < 0 && nsec > 0 {
		// Exact negative decimal: -1.5s is sec=-2, nsec=5e8.
		return fmt.Sprintf("-%d.%09d", -(sec + 1), 1e9-nsec)
	}
	return fmt.Sprintf("%d.%09d", sec, nsec)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// encodeNumber renders numeric values; scale >= 0 pads fixed-point values.
func encodeNumber(v interface{}, scale int64) string {
	switch n := v.(type) {
	case duckdb.Decimal:
		return formatScaled(n.Value, int(n.Scale))
	case *duckdb.Decimal:
		return formatScaled(n.Value, int(n.Scale))
	case *big.Int:
		return n.String()
	case big.Int:
		return n.String()
	case float64:
		return formatFloat(n, scale)
	case float32:
		return formatFloat(float64(n), scale)
	case bool:
		if n {
			return "1"
		}
		return "0"
	}
	return plainString(v)
}

func formatFloat(f float64, scale int64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "NaN"
	case scale >= 0:
		return strconv.FormatFloat(f, 'f', int(scale), 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// formatScaled renders an unscaled integer with scale fractional digits.
func formatScaled(unscaled *big.Int, scale int) string {
	if unscaled == nil {
		return "0"
	}
	s := new(big.Int).Abs(unscaled).String()
	if scale > 0 {
		if len(s) <= scale {
			s = strings.Repeat("0", scale-len(s)+1) + s
		}
		s = s[:len(s)-scale] + "." + s[len(s)-scale:]
	}
	if unscaled.Sign() < 0 {
		s = "-" + s
	}
	return s
}

// encodeJSON renders a semi-structured value the way Snowflake prints VARIANT:
// JSON with two-space indentation.
func encodeJSON(v interface{}) string {
	if s, ok := v.(string); ok {
		// DuckDB may hand back raw JSON text; keep valid JSON as is.
		if json.Valid([]byte(s)) {
			var parsed interface{}
			if err := json.Unmarshal([]byte(s), &parsed); err == nil {
				return marshalVariant(parsed)
			}
		}
		return marshalVariant(s)
	}
	return marshalVariant(jsonCompatible(v))
}

func marshalVariant(v interface{}) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// jsonCompatible converts driver values nested in lists/structs to JSON-friendly values.
func jsonCompatible(v interface{}) interface{} {
	switch x := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, e := range x {
			out[i] = jsonCompatible(e)
		}
		return out
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, e := range x {
			out[k] = jsonCompatible(e)
		}
		return out
	case duckdb.Map:
		out := make(map[string]interface{}, len(x))
		for k, e := range x {
			out[fmt.Sprint(k)] = jsonCompatible(e)
		}
		return out
	case duckdb.Decimal:
		return json.Number(formatScaled(x.Value, int(x.Scale)))
	case *big.Int:
		return json.Number(x.String())
	case time.Time:
		return x.Format("2006-01-02 15:04:05.000")
	case []byte:
		return strings.ToUpper(hex.EncodeToString(x))
	}
	return v
}

func plainString(v interface{}) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.Format("2006-01-02 15:04:05.999999999")
	case bool:
		return strconv.FormatBool(x)
	case duckdb.UUID:
		h := hex.EncodeToString(x[:])
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	case *duckdb.UUID:
		if x == nil {
			return ""
		}
		return plainString(*x)
	case fmt.Stringer:
		return x.String()
	case map[string]interface{}, []interface{}, duckdb.Map:
		return marshalVariant(jsonCompatible(x))
	}
	return fmt.Sprint(v)
}
