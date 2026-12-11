package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	auditPath = "/audit/v202601/events"

	// auditPageSize is the default of the API, whose maximum is undocumented.
	auditPageSize = 100
	maxAuditPages = 20

	defaultAuditLimit = 50
	maxAuditLimit     = 500
)

func registerAuditTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_audit_log",
		mcp.WithDescription("Find out what was changed in Kentik, by whom and when, e.g. before an alert: lists events of the audit log, newest first. Events that only read data are left out by default. Request payloads are never shown, as they may hold secrets. Kentik may restrict the audit log to administrators."),
		mcp.WithString("start_time", mcp.Description("Start time in RFC3339 format, e.g. 2025-01-01T00:00:00Z. Default: 24 hours before end_time")),
		mcp.WithString("end_time", mcp.Description("End time in RFC3339 format. Default: now")),
		mcp.WithString("user", mcp.Description("Filter: part of the user's email address, or a user ID")),
		mcp.WithString("action", mcp.Description("Filter: part of the action, e.g. 'delete', or an HTTP method")),
		mcp.WithString("object", mcp.Description("Filter: part of the type or name of the object, e.g. 'device' or 'edge1', or the ID of the object or its parent")),
		mcp.WithBoolean("include_reads", mcp.Description("Include events that only read data. Default: false")),
		mcp.WithNumber("limit", mcp.Description(fmt.Sprintf("Maximum number of events, newest first. Default: %d, maximum: %d", defaultAuditLimit, maxAuditLimit))),
	), makeAuditLogHandler(client))
}

func makeAuditLogHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := auditLog(ctx, client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

func auditLog(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (string, error) {
	end, err := optionalTime(request, "end_time", time.Now())
	if err != nil {
		return "", err
	}
	start, err := optionalTime(request, "start_time", end.Add(-24*time.Hour))
	if err != nil {
		return "", err
	}
	if !start.Before(end) {
		return "", errors.New("start_time must be before end_time")
	}
	var filter auditFilter
	for key, value := range map[string]*string{"user": &filter.user, "action": &filter.action, "object": &filter.object} {
		if *value, err = optionalFilter(request, key); err != nil {
			return "", err
		}
	}
	if filter.reads, err = optionalBool(request, "include_reads", false); err != nil {
		return "", err
	}
	limit, err := optionalInt(request, "limit", defaultAuditLimit, 1, maxAuditLimit)
	if err != nil {
		return "", err
	}

	log, err := readAuditLog(ctx, client, start, end, filter, limit)
	if err != nil && log.read == 0 {
		hint := ""
		if strings.HasPrefix(err.Error(), "API error 403") {
			hint = " (the audit log may be restricted to administrators)"
		}
		return "", fmt.Errorf("failed to read the audit log%s: %w", hint, err)
	}

	var notes []string
	incomplete := ""
	switch {
	case err != nil:
		incomplete = fmt.Sprintf("reading failed after %d events: %v", log.read, err)
	case log.unfinished:
		incomplete = fmt.Sprintf("only %d events of all kinds were read, and there may be more; narrow the time range", log.read)
	}
	if incomplete != "" {
		if !log.oldest.IsZero() {
			incomplete += fmt.Sprintf(". Those read are from %s to %s, in UTC", log.oldest.UTC().Format(queryTimeFormat), log.newest.UTC().Format(queryTimeFormat))
		}
		notes = append(notes, "Warning: the list is incomplete: "+incomplete+".")
	}
	if log.unreadable > 0 {
		notes = append(notes, fmt.Sprintf("Warning: %d events are missing, as they could not be parsed.", log.unreadable))
	}
	atLeast := ""
	if incomplete != "" || log.enough {
		atLeast = "at least "
	}
	shown := log.matches[:min(len(log.matches), limit)]
	if len(shown) < len(log.matches) {
		notes = append(notes, fmt.Sprintf("Showing %d of %s%d matching events. To see more, raise the limit, narrow the time range or add filters.", len(shown), atLeast, len(log.matches)))
	}
	if log.hiddenReads > 0 {
		notes = append(notes, fmt.Sprintf("Left out %s%d matching events that only read data. Set include_reads to see them.", atLeast, log.hiddenReads))
	}

	var sb strings.Builder
	window := fmt.Sprintf("from %s to %s UTC", start.UTC().Format(queryTimeFormat), end.UTC().Format(queryTimeFormat))
	if len(shown) == 0 {
		what := "matching events"
		if !filter.reads {
			what = "matching changes"
		}
		where := ""
		if incomplete != "" || log.unreadable > 0 {
			where = " among the events that could be read"
		}
		fmt.Fprintf(&sb, "No %s found in the Kentik audit log %s%s.\n", what, window, where)
		for _, n := range notes {
			sb.WriteString("\n" + n + "\n")
		}
		return sb.String(), nil
	}

	fmt.Fprintf(&sb, "## Kentik audit log (%d events)\n\nEvents %s, newest first.\n\n", len(shown), window)
	for _, n := range notes {
		sb.WriteString(n + "\n\n")
	}
	sb.WriteString("| Time (UTC) | User | Action | Object | Detail |\n|---|---|---|---|---|\n")
	for _, e := range shown {
		t := "unknown"
		if !e.time.IsZero() {
			t = e.time.UTC().Format(queryTimeFormat)
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s |\n", t,
			truncate(e.user, 80), truncate(e.action, 60), truncate(e.object, 120), truncate(e.detail, 160))
	}
	return sb.String(), nil
}

// auditResult holds what was read from the audit log.
type auditResult struct {
	matches     []auditEntry // newest first
	read        int          // all events, matching or not
	hiddenReads int          // events that match except for only reading data
	unreadable  int

	oldest, newest time.Time // of all events

	enough     bool // stopped early as older events are not needed
	unfinished bool // there may be events that should have been read
}

// readAuditLog reads the events from start to end. The API neither filters
// events nor documents their order, so it needs to read all of them, unless
// they turn out to be sorted from newest to oldest. If it fails, it returns the
// events so far with the error.
func readAuditLog(ctx context.Context, client *kentik.Client, start, end time.Time, filter auditFilter, limit int) (log auditResult, err error) {
	defer func() {
		slices.SortStableFunc(log.matches, func(a, b auditEntry) int { return b.time.Compare(a.time) })
	}()

	type key struct{ id, time string }
	seen := make(map[key]bool)
	newestFirst := true
	var last time.Time
	offset := 0
	for range maxAuditPages {
		params := url.Values{
			"startTime": {start.UTC().Format(time.RFC3339)},
			"endTime":   {end.UTC().Format(time.RFC3339)},
			"offset":    {strconv.Itoa(offset)},
			"limit":     {strconv.Itoa(auditPageSize)},
		}
		data, err := client.V6(ctx, "GET", auditPath+"?"+params.Encode(), nil)
		if err != nil {
			return log, err
		}
		var resp struct {
			Events []json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return log, fmt.Errorf("parse audit events: %w", err)
		}
		// A short page may not be the last one, as the API might limit their size.
		if len(resp.Events) == 0 {
			return log, nil
		}
		offset += len(resp.Events)

		added := false
		for _, raw := range resp.Events {
			var e auditEvent
			if json.Unmarshal(raw, &e) != nil {
				// Use the JSON to recognize it if it is repeated.
				if k := (key{id: string(raw)}); !seen[k] {
					seen[k] = true
					added = true
					log.read++
					log.unreadable++
				}
				continue
			}
			// New events may shift older ones to the next page.
			id := strings.Trim(string(e.ID), `"`)
			if k := (key{id, e.Time}); id != "" && id != "0" && id != "null" {
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			added = true
			log.read++

			entry := e.entry()
			if t := entry.time; t.IsZero() {
				newestFirst = false
			} else {
				if !last.IsZero() && t.After(last) {
					newestFirst = false
				}
				last = t
				if log.oldest.IsZero() || t.Before(log.oldest) {
					log.oldest = t
				}
				if t.After(log.newest) {
					log.newest = t
				}
			}
			switch {
			case !filter.match(e, entry):
			case !filter.reads && e.onlyReads():
				log.hiddenReads++
			default:
				log.matches = append(log.matches, entry)
			}
		}
		if !added { // the API repeats itself
			log.unfinished = true
			return log, nil
		}
		if len(log.matches) > limit && newestFirst && log.newest.After(log.oldest) {
			log.enough = true
			return log, nil
		}
	}
	log.unfinished = true
	return log, nil
}

// auditEvent holds the fields of an audit event that are needed. It leaves out
// those that may hold secrets or needless personal data: the request payload,
// the metadata, the IP address and the user agent.
type auditEvent struct {
	ID         json.RawMessage `json:"id"` // a string or number
	Time       string          `json:"ctime"`
	UserID     string          `json:"userId"`
	KentikID   string          `json:"kentikUserId"`
	Email      string          `json:"kentikUserEmail"`
	Method     string          `json:"apiMethod"`
	Path       string          `json:"apiPath"`
	Action     string          `json:"apiAction"`
	ObjectType string          `json:"objectType"`
	ObjectName string          `json:"objectName"`
	ObjectID   string          `json:"objectId"`
	ParentID   string          `json:"parentId"`
	Source     string          `json:"source"`
	Title      string          `json:"titleField"`
	Generic    struct {        // set for events other than requests
		Source string `json:"eventSource"`
		Action string `json:"action"`
		Type   string `json:"eventType"`
		Owner  string `json:"owner"`
	} `json:"generic"`
}

func (e auditEvent) action() string {
	return cmp.Or(e.Action, e.Generic.Action, e.Method)
}

// readPaths are the paths of POST requests that only read data. Like others,
// this server sends them.
var readPaths = []string{
	"/api/v5/query/topXdata", "/api/v5/query/url",
	"/v202505/alerts", "/v202505/policies/list",
	bgpPath + "/metrics", bgpPath + "/routes",
	"/synthetics/v202309/results", "/synthetics/v202309/trace",
}

// readActions are the actions of events that only read data.
var readActions = []string{"get", "list", "read", "view", "search", "query"}

// onlyReads reports whether the event changed nothing. If that is unclear, it
// is false, as changes must not be missed.
func (e auditEvent) onlyReads() bool {
	path, _, _ := strings.Cut(e.Path, "?")
	switch strings.ToUpper(e.Method) {
	case "GET", "HEAD", "OPTIONS":
		return true
	case "POST":
		if slices.Contains(readPaths, strings.TrimSuffix(path, "/")) {
			return true
		}
	case "":
	default:
		return false
	}
	return slices.Contains(readActions, strings.ToLower(cmp.Or(e.Action, e.Generic.Action)))
}

// auditEntry is an audit event to show, without secrets.
type auditEntry struct {
	time                         time.Time // zero if unknown
	user, action, object, detail string
}

func (e auditEvent) entry() auditEntry {
	id := cmp.Or(e.KentikID, e.UserID)
	if id != "" {
		id = "user ID " + id
	}
	entry := auditEntry{
		user:   redact(cmp.Or(e.Email, e.Generic.Owner, id, "unknown")),
		action: redact(cmp.Or(e.action(), "unknown")),
	}
	entry.time, _ = time.Parse(time.RFC3339, e.Time)

	// Redact the parts, not the whole: a type such as "token" is no secret.
	object := []string{redact(cmp.Or(e.ObjectType, e.Generic.Type)), redact(e.ObjectName)}
	if e.ObjectID != "" {
		object = append(object, "(ID "+redact(e.ObjectID)+")")
	}
	entry.object = joinNonEmpty(" ", object...)

	// The query and fragment may hold secrets.
	path := e.Path
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	source := redact(cmp.Or(e.Source, e.Generic.Source))
	if source != "" {
		source = "via " + source
	}
	entry.detail = joinNonEmpty(", ", redact(e.Title), joinNonEmpty(" ", redact(e.Method), redact(path)), source)
	return entry
}

// joinNonEmpty joins the parts that are not empty.
func joinNonEmpty(sep string, parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), sep)
}

// auditFilter selects audit events. Empty fields match all of them.
type auditFilter struct {
	user, action, object string
	reads                bool // include events that only read data
}

func (f auditFilter) match(e auditEvent, entry auditEntry) bool {
	contains := func(s, part string) bool { return strings.Contains(strings.ToLower(s), strings.ToLower(part)) }
	if f.user != "" && !contains(e.Email, f.user) && !contains(e.Generic.Owner, f.user) && f.user != e.KentikID && f.user != e.UserID {
		return false
	}
	if f.action != "" && !contains(entry.action, f.action) && !strings.EqualFold(e.Method, f.action) {
		return false
	}
	return f.object == "" || contains(e.ObjectType, f.object) || contains(e.Generic.Type, f.object) ||
		contains(redact(e.ObjectName), f.object) || f.object == e.ObjectID || f.object == e.ParentID
}

const redacted = "[redacted]"

// secretPatterns match text that looks like a credential. What the first group
// matches is kept.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`()(?s)-----BEGIN .*`),
	// URLs such as https://user:password@example.com
	regexp.MustCompile(`(://)[^/\s@]+@`),
	// password=x, "api_token": "x"
	regexp.MustCompile(`(?i)([\w-]*(?:passw(?:or)?d|passphrase|secret|token|(?:api|access|private|auth)[_-]?key|authorization|credential|community|cookie|session[_-]?id)[\w-]*[\\"']*\s*[:=]\s*)(?:\\*"[^"]*"?|\\*'[^']*'?|(?:(?:bearer|basic|token)\s+)?[^\s,;&}]+)`),
	regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+)[\w+/=.~-]{16,}`),
	// /reset_password/x
	regexp.MustCompile(`(?i)(/(?:[\w-]*[_-])?(?:token|passw(?:or)?d|secret|reset|invit|activat)[\w-]*/)[^/\s]+`),
	// tokens of other services, and JSON Web Tokens
	regexp.MustCompile(`()\b(?:xox[a-z]-|gh[a-z]_|github_pat_|glpat-|sk-|AKIA|eyJ)[\w.~+/=-]{8,}`),
}

var (
	wordPattern   = regexp.MustCompile(`[\w+=.~-]{20,}`)
	opaquePattern = regexp.MustCompile(`[A-Za-z0-9+=]{20,}`)
)

// redact replaces what looks like a credential in s, and puts s on one line.
func redact(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for _, p := range secretPatterns {
		s = p.ReplaceAllString(s, "${1}"+redacted)
	}
	// Redact words with long random strings. Unlike interface names such as
	// HundredGigabitEthernet10, these alternate between letters and digits.
	return wordPattern.ReplaceAllStringFunc(s, func(word string) string {
		for _, run := range opaquePattern.FindAllString(word, -1) {
			changes := 0
			for i := 1; i < len(run); i++ {
				if isDigit(run[i]) != isDigit(run[i-1]) {
					changes++
				}
			}
			if changes >= 3 {
				return redacted
			}
		}
		return word
	})
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
