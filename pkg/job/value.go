package job

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
)

// metricValue converts a non-NULL BigQuery value to a sample value. The error
// names the type and not the value, which may be sensitive.
func metricValue(v bigquery.Value) (float64, error) {
	switch v := v.(type) {
	case int64:
		return float64(v), nil
	case float64:
		return v, nil
	case *big.Rat: // NUMERIC and BIGNUMERIC
		f, _ := v.Float64()
		return f, nil
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	case time.Time: // TIMESTAMP
		return float64(v.UnixMicro()) / 1e6, nil
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, errors.New("a STRING value is not a number")
		}
		return f, nil
	default:
		return 0, fmt.Errorf("a value of type %T can't be a metric", v)
	}
}

// labelValue formats a BigQuery value as a label value. NULL is "<nil>".
func labelValue(v bigquery.Value) string {
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}
