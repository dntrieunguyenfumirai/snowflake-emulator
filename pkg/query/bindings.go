package query

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Binding validation regexes to prevent SQL injection.
var (
	// Date format: YYYY-MM-DD
	dateRegex = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	// Time format: HH:MM:SS or HH:MM:SS.fraction
	timeRegex = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}(\.\d+)?$`)
	// Timestamp format: YYYY-MM-DD HH:MM:SS or YYYY-MM-DDTHH:MM:SS with optional timezone
	timestampRegex = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?([+-]\d{2}:?\d{2}|Z)?$`)
	// Epoch-based values sent by the drivers (millis, nanos), optionally followed by a TZ offset.
	epochRegex   = regexp.MustCompile(`^-?\d+$`)
	epochTZRegex = regexp.MustCompile(`^(-?\d+) (\d+)$`)
	integerRegex = regexp.MustCompile(`^[+-]?\d+(\.\d*)?$`)
	hexRegex     = regexp.MustCompile(`^[0-9A-Fa-f]*$`)
)

// applyBindings replaces bind placeholders with SQL literals of the bound
// values. "?" placeholders take bindings "1", "2", ... in order; ":N" takes
// binding N. Placeholders inside strings, comments and identifiers are left alone.
func (e *Executor) applyBindings(sql string, bindings map[string]*QueryBindingValue) (string, error) {
	return BindParameters(sql, bindings)
}

// BindParameters substitutes bound values for the placeholders of sql.
func BindParameters(sql string, bindings map[string]*BindingValue) (string, error) {
	toks := tokenize(sql)
	var b strings.Builder
	seq := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		key := ""
		switch {
		case t.kind == tkParam:
			seq++
			key = strconv.Itoa(seq)
		case t.is(":") && i+1 < len(toks) && toks[i+1].kind == tkNumber && epochRegex.MatchString(toks[i+1].text) &&
			(i == 0 || !(toks[i-1].kind == tkIdent || toks[i-1].kind == tkQIdent || toks[i-1].is(")") || toks[i-1].is("]"))):
			key = toks[i+1].text
			i++
		}
		if key == "" {
			b.WriteString(t.text)
			continue
		}
		binding, ok := bindings[key]
		if !ok {
			return "", fmt.Errorf("no value bound for parameter %s", key)
		}
		value, err := formatBindingValue(binding)
		if err != nil {
			return "", fmt.Errorf("error formatting binding %s: %w", key, err)
		}
		b.WriteString(value)
	}
	return b.String(), nil
}

// snowflakeStringLiteral quotes s as a Snowflake string literal, escaping
// backslashes (Snowflake treats them as escape characters) and quotes.
func snowflakeStringLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// formatBindingValue formats a binding value as a SQL literal. It accepts both
// the textual forms (2024-01-02) and the epoch forms the drivers send: DATE in
// epoch milliseconds, TIME in nanoseconds since midnight, TIMESTAMP_* in epoch
// nanoseconds (TIMESTAMP_TZ followed by the offset in minutes + 1440).
//
//nolint:gocyclo // switch statement for type handling inherently has many branches
func formatBindingValue(b *QueryBindingValue) (string, error) {
	if b == nil || b.Null {
		return ValueNull, nil
	}
	v := strings.TrimSpace(b.Value)

	switch strings.ToUpper(b.Type) {
	case "FIXED", "INTEGER", "INT", "BIGINT", "SMALLINT", "TINYINT":
		if !integerRegex.MatchString(v) {
			return "", fmt.Errorf("invalid integer value: %s", b.Value)
		}
		return v, nil

	case "REAL", "FLOAT", "DOUBLE", "NUMBER", "DECIMAL":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return "", fmt.Errorf("invalid float value: %s", b.Value)
		}
		switch {
		case math.IsNaN(f):
			return "'NaN'::DOUBLE", nil
		case math.IsInf(f, 1):
			return "'inf'::DOUBLE", nil
		case math.IsInf(f, -1):
			return "'-inf'::DOUBLE", nil
		}
		return v, nil

	case "BOOLEAN":
		switch strings.ToLower(v) {
		case "true", "1", "t", "yes", "y", "on":
			return "TRUE", nil
		case "false", "0", "f", "no", "n", "off":
			return "FALSE", nil
		}
		return "", fmt.Errorf("invalid BOOLEAN value: %s", b.Value)

	case "DATE":
		if dateRegex.MatchString(v) {
			return "DATE '" + v + "'", nil
		}
		if epochRegex.MatchString(v) {
			ms, _ := strconv.ParseInt(v, 10, 64)
			return "DATE '" + time.UnixMilli(ms).UTC().Format("2006-01-02") + "'", nil
		}
		return "", fmt.Errorf("invalid DATE format: %s (expected YYYY-MM-DD)", b.Value)

	case "TIME":
		if timeRegex.MatchString(v) {
			return "TIME '" + v + "'", nil
		}
		if epochRegex.MatchString(v) {
			ns, _ := strconv.ParseInt(v, 10, 64)
			d := time.Duration(ns)
			return fmt.Sprintf("TIME '%02d:%02d:%02d.%06d'", int(d.Hours())%24, int(d.Minutes())%60,
				int(d.Seconds())%60, (ns%int64(time.Second))/int64(time.Microsecond)), nil
		}
		return "", fmt.Errorf("invalid TIME format: %s (expected HH:MM:SS)", b.Value)

	case "TIMESTAMP", "TIMESTAMP_NTZ", "TIMESTAMP_LTZ", "DATETIME":
		if timestampRegex.MatchString(v) {
			return "TIMESTAMP '" + v + "'", nil
		}
		if epochRegex.MatchString(v) {
			ns, _ := strconv.ParseInt(v, 10, 64)
			return "TIMESTAMP '" + time.Unix(0, ns).UTC().Format("2006-01-02 15:04:05.999999") + "'", nil
		}
		return "", fmt.Errorf("invalid TIMESTAMP format: %s (expected YYYY-MM-DD HH:MM:SS)", b.Value)

	case "TIMESTAMP_TZ":
		if timestampRegex.MatchString(v) {
			return "TIMESTAMPTZ '" + v + "'", nil
		}
		if m := epochTZRegex.FindStringSubmatch(v); m != nil {
			ns, _ := strconv.ParseInt(m[1], 10, 64)
			off, _ := strconv.Atoi(m[2])
			loc := time.FixedZone("", (off-1440)*60)
			return "TIMESTAMPTZ '" + time.Unix(0, ns).In(loc).Format("2006-01-02 15:04:05.999999-07:00") + "'", nil
		}
		if epochRegex.MatchString(v) {
			ns, _ := strconv.ParseInt(v, 10, 64)
			return "TIMESTAMPTZ '" + time.Unix(0, ns).UTC().Format("2006-01-02 15:04:05.999999-07:00") + "'", nil
		}
		return "", fmt.Errorf("invalid TIMESTAMP_TZ format: %s", b.Value)

	case "BINARY":
		if !hexRegex.MatchString(v) || len(v)%2 != 0 {
			return "", fmt.Errorf("invalid BINARY value: %s (expected hex)", b.Value)
		}
		return "FROM_HEX('" + v + "')", nil

	case ValueNull:
		return ValueNull, nil

	default:
		// TEXT, VARCHAR, VARIANT (as JSON text), ...
		return snowflakeStringLiteral(b.Value), nil
	}
}
