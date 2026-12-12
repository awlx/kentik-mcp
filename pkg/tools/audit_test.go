package tools_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type auditEvents []map[string]any

// auditServer returns pages of audit events.
type auditServer struct {
	events   auditEvents
	pageSize int             // if it is less than requested
	fail     map[int]string  // offset to body of error 500
	stuck    bool            // ignores the offset
	window   string          // "inclusive" or "exclusive" to apply the time range
	requests []*http.Request // all of them
}

func (s *auditServer) respond(r *http.Request) (int, string) {
	s.requests = append(s.requests, r)
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	if body, ok := s.fail[offset]; ok {
		return 500, body
	}
	if s.stuck {
		offset = 0
	}
	size, _ := strconv.Atoi(q.Get("limit"))
	if s.pageSize > 0 {
		size = min(size, s.pageSize)
	}
	var events auditEvents
	for _, e := range s.events {
		ctime, _ := e["ctime"].(string)
		at, err := time.Parse(time.RFC3339, ctime)
		start, _ := time.Parse(time.RFC3339, q.Get("startTime"))
		end, _ := time.Parse(time.RFC3339, q.Get("endTime"))
		if s.window != "" && err == nil && (at.Before(start) || at.After(end) || s.window == "exclusive" && (at.Equal(start) || at.Equal(end))) {
			continue
		}
		events = append(events, e)
	}
	offset = min(offset, len(events))
	page := events[offset:min(offset+size, len(events))]
	data, err := json.Marshal(map[string]any{"events": page})
	if err != nil {
		return 500, err.Error()
	}
	return 200, string(data)
}

func (s *auditServer) callAudit(t *testing.T, args map[string]any) (got string, isError bool) {
	t.Helper()
	s.requests = nil
	res, err := transport(s.respond).call(t, t.Context(), "kentik_audit_log", args)
	if err != nil {
		t.Fatal(err)
	}
	return text(t, res), res.IsError
}

var auditBase = time.Date(2025, 1, 31, 12, 0, 0, 0, time.UTC)

// auditUpdate returns an event from a number of minutes before auditBase.
func auditUpdate(minutes int) map[string]any {
	return map[string]any{
		"id":    strconv.Itoa(1000 + minutes),
		"ctime": auditBase.Add(-time.Duration(minutes) * time.Minute).Format(time.RFC3339Nano),
		// unlike an ID, the name does not occur in any other text
		"objectName": fmt.Sprintf("dev<%d>", minutes), "objectType": "device",
		"apiMethod": "PUT", "apiAction": "Update", "kentikUserEmail": "user@example.com",
	}
}

func auditUpdates(n int) auditEvents {
	var events auditEvents
	for i := range n {
		events = append(events, auditUpdate(i))
	}
	return events
}

func TestAuditLogRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))) // later than the times below
		now := time.Now().UTC()
		for _, tt := range []struct {
			args       map[string]any
			start, end string
		}{
			{nil, now.Add(-24 * time.Hour).Format(time.RFC3339), now.Format(time.RFC3339)},
			{map[string]any{"end_time": "2025-01-31T12:00:00+02:00"}, "2025-01-30T10:00:00Z", "2025-01-31T10:00:00Z"},
			{map[string]any{"start_time": "2025-01-30T00:00:00.9Z", "end_time": "2025-01-31T00:00:00.1Z"}, "2025-01-30T00:00:00Z", "2025-01-31T00:00:01Z"},
			{map[string]any{"start_time": "2025-01-30T00:00:00Z", "end_time": "2025-01-31T00:00:00Z"}, "2025-01-30T00:00:00Z", "2025-01-31T00:00:00Z"},
			{map[string]any{"start_time": "2025-01-01T00:00:00Z", "end_time": "2025-01-31T00:00:00Z"}, "2025-01-01T00:00:00Z", "2025-01-31T00:00:00Z"},
			{map[string]any{"end_time": "2999-01-01T00:00:00Z"}, now.Add(-24 * time.Hour).Format(time.RFC3339), now.Format(time.RFC3339)},
			{map[string]any{"start_time": now.Add(-time.Hour).Format(time.RFC3339), "end_time": "2999-01-01T00:00:00Z"}, now.Add(-time.Hour).Format(time.RFC3339), now.Format(time.RFC3339)},
		} {
			var s auditServer
			got, isError := s.callAudit(t, tt.args)
			checkContains(t, got, "No matching changes found")
			if isError || len(s.requests) != 1 {
				t.Fatalf("%d requests: %s", len(s.requests), got)
			}
			r := s.requests[0]
			if got := r.Method + " " + r.URL.Scheme + "://" + r.URL.Host + r.URL.Path; got != "GET "+grpcHost+"/audit/v202601/events" {
				t.Error(got)
			}
			want := url.Values{"startTime": {tt.start}, "endTime": {tt.end}, "offset": {"0"}, "limit": {"100"}}
			if got := r.URL.Query(); got.Encode() != want.Encode() {
				t.Errorf("got %v, want %v", got, want)
			}
			if r.Body != nil {
				t.Error("request has a body")
			}
		}
	})
}

func TestAuditLogArguments(t *testing.T) {
	for _, args := range []map[string]any{
		{"start_time": "yesterday"}, {"end_time": "2025-01-31"}, {"start_time": 5},
		{"start_time": "2025-01-31T00:00:00Z", "end_time": "2025-01-31T00:00:00Z"},
		{"start_time": "2999-01-01T00:00:00Z"},
		{"start_time": "2999-01-01T00:00:00Z", "end_time": "2999-01-02T00:00:00Z"}, // after now
		{"start_time": "2024-12-31T23:59:59Z", "end_time": "2025-01-31T00:00:00Z"},
		{"start_time": "2025-01-01T00:00:00Z", "end_time": "2999-01-02T00:00:00Z"},
		{"limit": 0}, {"limit": 201}, {"limit": 1.5}, {"limit": "many"},
		{"user": true}, {"action": []string{"x"}}, {"object": false}, {"include_reads": "maybe"},
	} {
		var s auditServer
		if got, isError := s.callAudit(t, args); !isError || len(s.requests) > 0 {
			t.Errorf("%v: %d requests: %s", args, len(s.requests), got)
		}
	}
}

func auditSample() auditEvents {
	return auditEvents{
		{"id": "1", "ctime": "2025-01-31T10:00:00.123Z", "userId": "7", "kentikUserId": "7", "kentikUserEmail": "a@example.com",
			"apiMethod": "PUT", "apiPath": "/device/v202504beta2/device/5?x=query", "apiAction": "Update", "source": "API",
			"objectType": "device", "objectName": "edge1|a", "objectId": "5", "parentId": "77", "titleField": "Update device",
			"ipAddress": "192.0.2.9", "userAgent": "agent/1", "authority": "grpc.api", "eventPayload": `{"password":"hunter2"}`},
		{"id": 2, "ctime": "2025-01-31T11:00:00Z", "generic": map[string]any{"eventSource": "portal", "action": "Delete",
			"eventType": "policy", "owner": "b@example.com", "metadata": map[string]any{"token": "hunter3"}}},
		{"id": "3", "ctime": "2025-01-31T11:30:00Z", "kentikUserEmail": "a@example.com", "apiMethod": "GET", "apiPath": "/device/v202504beta2/device"},
		{"id": "4", "ctime": "2025-01-31T11:31:00Z", "apiMethod": "POST", "apiPath": "/api/v5/query/topXdata"},
		{"id": "5", "ctime": "2025-01-31T11:32:00Z", "apiMethod": "POST", "apiAction": "List", "generic": nil},
		{"id": "6", "userId": "8", "apiMethod": "DELETE", "apiAction": "Get"},
		{"id": "7", "ctime": "2025-01-31T11:33:00Z", "apiMethod": "POST", "apiPath": "/unknown"},
	}
}

func TestAuditLog(t *testing.T) {
	s := auditServer{events: auditSample()}
	got, _ := s.callAudit(t, map[string]any{"start_time": "2025-01-31T00:00:00Z", "end_time": "2025-01-31T12:00:00Z"})
	want := `## Kentik audit log (4 events)

Events from 2025-01-31 00:00:00 to 2025-01-31 12:00:00 UTC, newest first.

Left out 3 matching events that only read data. Set include_reads to see them.

| Time (UTC) | User | Action | Object | Detail |
|---|---|---|---|---|
| 2025-01-31 11:33:00 | unknown | POST |  | POST /unknown |
| 2025-01-31 11:00:00 | b@example.com | Delete | policy | via portal |
| 2025-01-31 10:00:00 | a@example.com | Update | device edge1\|a (ID 5) | Update device, PUT /device/v202504beta2/device/5, via API |
| unknown | user ID 8 | Get |  | DELETE |
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	got, _ = s.callAudit(t, map[string]any{"include_reads": true})
	checkContains(t, got, "(7 events)", "/api/v5/query/topXdata")
	checkAbsent(t, got, "Left out")
}

func TestAuditLogFilters(t *testing.T) {
	const edge, policy = "edge1", "| policy |"
	for _, tt := range []struct {
		args   map[string]any
		events int
		want   string
	}{
		{map[string]any{"user": "A@example"}, 1, edge},
		{map[string]any{"user": "b@"}, 1, policy},
		{map[string]any{"user": 7}, 1, edge},
		{map[string]any{"user": "8"}, 1, "user ID 8"},
		{map[string]any{"action": "upd"}, 1, edge},
		{map[string]any{"action": "put"}, 1, edge},
		{map[string]any{"action": "delete"}, 2, policy},
		{map[string]any{"object": "EDGE1"}, 1, edge},
		{map[string]any{"object": "Device"}, 1, edge},
		{map[string]any{"object": "pol"}, 1, policy},
		{map[string]any{"object": 5}, 1, edge},
		{map[string]any{"object": "77"}, 1, edge},
		{map[string]any{"user": "a@", "include_reads": true}, 2, edge},
		{map[string]any{"user": "a@"}, 1, "Left out 1 matching events"},
		{map[string]any{"user": "a@", "action": "delete"}, 0, "No matching changes found"},
		{map[string]any{"user": "nobody", "include_reads": true}, 0, "No matching events found"},
	} {
		s := auditServer{events: auditSample()}
		got, isError := s.callAudit(t, tt.args)
		checkContains(t, got, tt.want)
		if rows := max(strings.Count(got, "\n| ")-1, 0); isError || rows != tt.events {
			t.Errorf("%v: %d events:\n%s", tt.args, rows, got)
		}
	}
}

func TestAuditLogRedaction(t *testing.T) {
	// made up, and split so that scanners do not mistake it for a real one
	opaque := "a1b2c3d4e5f6" + "a1b2c3d4e5f6a1b2c3d4"
	for _, secret := range []string{
		"password=hunter2", `{"api_token": "hunter2 x"}`, `{\"apiKey\":\"hunter2 x\"}`, "snmp_community: hunter2",
		"Authorization: Bearer hunter2", "Bearer hunter2hunter2hunter2", "https://u:hunter2@example.com/",
		"x /user/reset_password/hunter2/y", "key " + opaque + "hunter2", "xoxb-hunter2hunter2", "ghp_hunter2hunter2",
		"-----BEGIN PRIVATE KEY-----\nhunter2", "session_id='hunter2 x'",
		"https://user:p@hunter2@example.com/hook", "https://user:p/hunter2@example.com", "https://user:p?hunter2@example.com",
		"pwd=hunter2", "pass: hunter2", "db_pwd=hunter2", "dbPass=hunter2", "sig=hunter2", "password=a,hunter2",
		"password=a;hunter2", `password="a\"b hunter2"`, "Cookie: a=1; b=hunter2", "Set-Cookie: a=1; b=hunter2",
		`"Cookie": "a=1; b=hunter2"`, "Authorization: Digest a=1, b=hunter2", "Authorization=Custom a hunter2",
		"https://example.com/hook?key=hunter2", "call /hook?hunter2", "hook?x=hunter2", "https://example.com/#hunter2",
		"sk-proj-a1b2c3d4e5f6-hunter2", "Basic aHVudGVyMjo=",
		"pass\u200bword=hunter2", "pass\u202eword=hunter2", "pass\U000E0041word=hunter2", "pass\x00word=hunter2",
		"pass\x1bword=hunter2", "pass\uE000word=hunter2", "pass\u00adword=hunter2",
	} {
		for _, field := range []string{"objectName", "titleField", "apiPath", "apiAction", "objectId", "kentikUserEmail", "source"} {
			if field == "objectId" && (strings.HasPrefix(secret, "key ") || strings.HasPrefix(secret, "sk-")) {
				continue // IDs may be random
			}
			e := auditUpdate(1)
			e[field] = secret
			got, _ := (&auditServer{events: auditEvents{e}}).callAudit(t, nil)
			checkAbsent(t, got, "hunter2", "aHVudGVy", secret)
			if field != "apiPath" || !strings.ContainsAny(secret, "?#") { // its query is removed
				checkContains(t, got, "[redacted]")
			}
		}
	}

	e := auditUpdate(1)
	e["eventPayload"], e["ipAddress"], e["userAgent"], e["authority"] = "PAYLOAD", "192.0.2.9", "AGENT", "AUTHORITY"
	e["apiPath"] = "/x?key=QUERY"
	e["generic"] = map[string]any{"metadata": map[string]any{"a": "METADATA"}}
	got, _ := (&auditServer{events: auditEvents{e}}).callAudit(t, nil)
	checkAbsent(t, got, "PAYLOAD", "192.0.2.9", "AGENT", "AUTHORITY", "QUERY", "METADATA")

	// Invisible characters and controls do not reach the reader.
	e = auditUpdate(1)
	e["objectName"] = "a\x00b\x1b[31mc\u200bd\u202ee\U000E0041f\uE000g\u00adh\x7fi"
	got, _ = (&auditServer{events: auditEvents{e}}).callAudit(t, nil)
	checkContains(t, got, "device ab[31mcdefghi |")

	for _, name := range []string{
		"HundredGigabitEthernet10", "TwentyFiveGigE0/0/0/1", "customer_port_channel_100ge_ams_2", "edge1.ams1.example.com",
		"00000000-1111-2222-3333-444444444444", "API token", "Reset password", "2001:db8::1", "/presets/5/x", "user@example.com",
		"sk-bratislava-core1", "sk-bratislava-datacenter-core-router-1", "gha_runner_pool1", "Compass: north", "What changed? All",
	} {
		e := auditUpdate(1)
		e["objectName"] = name
		got, _ := (&auditServer{events: auditEvents{e}}).callAudit(t, nil)
		checkContains(t, got, "device "+name+" |")
	}
}

// TestAuditLogRandomIDs checks that IDs are shown even if they look random.
func TestAuditLogRandomIDs(t *testing.T) {
	const id = "0a1b2c3d4e5f0a1b2c3d4e5f"
	e := auditUpdate(1)
	e["objectId"], e["kentikUserId"], e["kentikUserEmail"] = id, id, ""
	got, _ := (&auditServer{events: auditEvents{e}}).callAudit(t, map[string]any{"object": id})
	checkContains(t, got, "(ID "+id+")", "user ID "+id)
}

// TestAuditLogRedactedFilter checks that filters neither miss redacted text
// silently nor reveal it.
func TestAuditLogRedactedFilter(t *testing.T) {
	e := auditUpdate(1)
	e["objectName"] = "BGP community: customer-x"
	s := auditServer{events: auditEvents{e, auditUpdate(2)}}
	right, _ := s.callAudit(t, map[string]any{"object": "customer-x"})
	checkContains(t, right, "No matching changes found", "Warning: 1 other events may match too")
	wrong, _ := s.callAudit(t, map[string]any{"object": "customer-y"})
	cut := func(s string) string { _, after, _ := strings.Cut(s, "\n"); return after } // without the time
	if cut(right) != cut(wrong) {
		t.Errorf("a filter reveals redacted text:\n%s\n%s", right, wrong)
	}

	// Invisible characters do not make text uncertain.
	e2 := auditUpdate(3)
	e2["objectName"] = "edge\u200b9"
	got, _ := (&auditServer{events: auditEvents{e2}}).callAudit(t, map[string]any{"object": "core"})
	checkAbsent(t, got, "Warning")
	got, _ = (&auditServer{events: auditEvents{e2}}).callAudit(t, map[string]any{"object": "edge9"})
	checkContains(t, got, "(1 events)")

	got, _ = s.callAudit(t, map[string]any{"object": "bgp comm"})
	checkContains(t, got, "(1 events)")
	checkAbsent(t, got, "Warning")
	for _, args := range []map[string]any{
		{"object": "customer-x", "user": "nobody"}, // certain not to match
		{"object": "customer-x", "action": "delete"},
		{"action": "update"},
	} {
		got, _ := s.callAudit(t, args)
		checkAbsent(t, got, "Warning")
	}
}

func TestAuditLogEscaping(t *testing.T) {
	e := auditUpdate(1)
	e["objectName"] = "a\r\n| b |" + strings.Repeat("é", 200)
	got, _ := (&auditServer{events: auditEvents{e}}).callAudit(t, nil)
	checkContains(t, got, `device a \| b \|é`, "é... |")
}

func TestAuditLogPaging(t *testing.T) {
	reversed := func(events auditEvents) auditEvents {
		slices.Reverse(events)
		return events
	}
	rotated := func(events auditEvents, n int) auditEvents {
		return append(events[len(events)-n:len(events):len(events)], events[:len(events)-n]...)
	}
	oneSecond := auditUpdates(4000)
	for _, e := range oneSecond {
		e["ctime"] = "2025-01-31T11:59:59.5Z"
	}
	repeated := auditUpdates(150)
	repeated = slices.Insert(repeated, 100, repeated[99], repeated[98])
	noTime := auditUpdates(150)
	delete(noTime[0], "ctime")

	for _, tt := range []struct {
		name     string
		server   auditServer
		args     map[string]any
		requests int
		events   int // shown
		want     []string
		absent   []string
	}{
		{"one page", auditServer{events: auditUpdates(3)}, nil, 2, 3, []string{"dev<2>"}, []string{"Warning", "Showing"}},
		{"newest first", auditServer{events: auditUpdates(300)}, nil, 5, 50,
			[]string{"dev<0>", "dev<49>", "Showing 50 of at least 300"}, []string{"Warning", "dev<50>"}},
		{"exactly the limit", auditServer{events: auditUpdates(100)}, map[string]any{"limit": 100}, 2, 100, nil, []string{"Warning", "Showing"}},
		{"oldest first", auditServer{events: reversed(auditUpdates(200))}, nil, 3, 50,
			[]string{"dev<0>", "dev<49>", "Showing 50 of 200"}, []string{"Warning", "dev<50>"}},
		{"newest on last page", auditServer{events: rotated(auditUpdates(150), 100)}, nil, 3, 50,
			[]string{"dev<0>", "dev<49>"}, []string{"Warning", "dev<50>"}},
		{"many, newest first", auditServer{events: auditUpdates(2100)}, nil, 5, 50,
			[]string{"dev<0>", "dev<49>", "of at least 300"}, []string{"Warning", "dev<50>"}},
		{"many, oldest first", auditServer{events: reversed(auditUpdates(2100))}, nil, 5, 50,
			[]string{"dev<0>", "dev<49>"}, []string{"Warning", "dev<50>"}},
		{"many, newest on last page", auditServer{events: rotated(auditUpdates(2100), 2000)}, nil, 5, 50,
			[]string{"dev<0>", "dev<49>"}, []string{"Warning", "dev<50>"}},
		{"many, high limit", auditServer{events: reversed(auditUpdates(2100))}, map[string]any{"limit": 200}, 0, 200,
			[]string{"dev<0>", "dev<199>"}, []string{"Warning", "dev<200>"}},
		{"exclusive time range", auditServer{events: reversed(auditUpdates(2100)), window: "exclusive"}, map[string]any{"limit": 200}, 0, 200,
			[]string{"dev<1>", "dev<199>"}, []string{"Warning", "dev<201>"}},
		{"unknown time", auditServer{events: noTime}, nil, 3, 50, []string{"dev<1>", "Showing 50 of 150"}, []string{"dev<0>"}},
		{"short pages", auditServer{events: auditUpdates(30), pageSize: 10}, nil, 4, 30, nil, []string{"Warning"}},
		{"repeated events", auditServer{events: repeated}, map[string]any{"limit": 200}, 3, 150, nil, []string{"Warning"}},
		{"too many", auditServer{events: oneSecond}, nil, 0, 50,
			[]string{"Warning: the list is incomplete: only ", "Any may be missing, even the newest."}, nil},
		{"too many to match", auditServer{events: auditUpdates(4000)}, map[string]any{"user": "nobody"}, 30, 0,
			[]string{"No matching changes found", "among the events that could be read", "Warning: the list is incomplete", "Only events before 2025-01-31 0"}, nil},
		{"offset ignored", auditServer{events: auditUpdates(300), stuck: true}, map[string]any{"limit": 200}, 2, 100,
			[]string{"Warning: the list is incomplete"}, nil},
		{"later failure", auditServer{events: auditUpdates(300), fail: map[int]string{100: "oops"}}, map[string]any{"limit": 200}, 2, 100,
			[]string{"Warning: the list is incomplete: reading failed after 100 events: API error 500: oops. Any may be missing"}, nil},
		{"failure without matches", auditServer{events: auditUpdates(300), fail: map[int]string{100: "oops"}}, map[string]any{"object": "x"}, 2, 0,
			[]string{"among the events that could be read", "API error 500: oops"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]any{"start_time": "2025-01-28T12:00:00Z", "end_time": "2025-01-31T12:00:00Z"}
			maps.Copy(args, tt.args)
			tt.server.window = cmp.Or(tt.server.window, "inclusive")
			got, isError := tt.server.callAudit(t, args)
			if isError {
				t.Error("unexpected error")
			}
			checkContains(t, got, tt.want...)
			checkAbsent(t, got, tt.absent...)
			if n := len(tt.server.requests); n != tt.requests && tt.requests > 0 || n > 30 {
				t.Errorf("%d requests, want %d", n, tt.requests)
			}
			if n := strings.Count(got, "dev<"); n != tt.events {
				t.Errorf("%d events, want %d", n, tt.events)
			}
		})
	}
}

func TestAuditLogErrors(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		want   string
	}{
		{500, "oops", "failed to read the audit log: API error 500: oops"},
		{403, "denied", "may be restricted to administrators"},
		{200, "<html>", "parse audit events"},
		{200, `{"events":{}}`, "parse audit events"},
	} {
		f := transport(func(*http.Request) (int, string) { return tt.status, tt.body })
		res, err := f.call(t, t.Context(), "kentik_audit_log", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Error("no error")
		}
		checkContains(t, text(t, res), tt.want)
	}

	// Without IDs, events cannot be told apart.
	s := auditServer{events: auditEvents{{"apiMethod": "PUT"}, {"id": nil, "apiMethod": "PUT"}, {"id": "0", "apiMethod": "PUT"}, {"id": "1", "apiMethod": "PUT"}, {"id": "2", "ctime": 5}}}
	got, _ := s.callAudit(t, nil)
	checkContains(t, got, "(4 events)", "Warning: 1 events are missing, as they could not be parsed.")
}

func TestAuditLogReadPaths(t *testing.T) {
	var events auditEvents
	for i, path := range []string{"/v202505/policies/list?x=1", "/v202505/policies/list#x", "/v202505/policies/list/", "/v202505/policies"} {
		e := auditUpdate(i)
		e["apiMethod"], e["apiPath"], e["apiAction"] = "POST", path, ""
		events = append(events, e)
	}
	got, _ := (&auditServer{events: events}).callAudit(t, nil)
	checkContains(t, got, "(1 events)", "dev<3>", "Left out 3 matching events")
}
