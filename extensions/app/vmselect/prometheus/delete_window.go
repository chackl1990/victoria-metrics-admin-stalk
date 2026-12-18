// Local single-node extension for vm-local r3.
package prometheus

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func deleteWindow(r *http.Request) (int64, int64, bool, error) {
	bad := func(reason string) (int64, int64, bool, error) {
		return 0, 0, false, fmt.Errorf("delete_series: %s", reason)
	}
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		return bad("invalid query encoding")
	}
	if r.Method == http.MethodDelete && r.ContentLength != 0 {
		return bad("use URL parameters with DELETE")
	}
	if r.ContentLength != 0 && !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
		return bad("expected form data")
	}
	if err := r.ParseForm(); err != nil {
		return bad("invalid form")
	}
	for k := range r.Form {
		switch k {
		case "match", "match[]", "start", "end", "authKey", "timeout", "extra_label", "extra_filters", "extra_filters[]", "trace":
		default:
			return bad("unknown parameter " + k)
		}
	}
	a, b := r.Form["start"], r.Form["end"]
	if len(a) == 0 && len(b) == 0 {
		return 0, 0, false, nil
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		return bad("use POST or DELETE for range deletion")
	}
	if len(a) != 1 || len(b) != 1 {
		return bad("provide start and end exactly once")
	}
	from, ok := parseDeleteTime(a[0])
	if !ok {
		return bad("invalid start")
	}
	to, ok := parseDeleteTime(b[0])
	if !ok || to < from {
		return bad("invalid end or reversed range")
	}
	return from, to, true, nil
}

func parseDeleteTime(s string) (int64, bool) {
	const maxMS = int64(1<<63-1) / 1000000
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		v := t.UnixMilli()
		return v, v >= 0 && v <= maxMS && t.Nanosecond()%1000000 == 0
	}
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	if len(s) <= 10 {
		n *= 1000
	} else if len(s) != 13 {
		return 0, false
	}
	return n, n <= maxMS
}
