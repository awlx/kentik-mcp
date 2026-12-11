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
	"unicode"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	auditPath = "/audit/v202601/events"

	// auditPageSize is the default of the API, whose maximum is undocumented.
	auditPageSize = 100

	// maxAuditPages limits the requests per call, and maxAuditWindowPages those
	// for one time window. Smaller windows follow if there are more events.
	maxAuditPages       = 30
	maxAuditWindowPages = 20

	defaultAuditLimit = 50

	// maxAuditSpan is how far back the API reads by default.
	maxAuditSpan  = 30 * 24 * time.Hour
	maxAuditLimit = 200
)

func registerAuditTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_audit_log",
		mcp.WithDescription("Find out what was changed in Kentik, by whom and when, e.g. before an alert: lists events of the audit log, newest first. Events that only read data are left out by default. Request payloads are never shown, as they may hold secrets. Kentik may restrict the audit log to administrators."),
		mcp.WithString("start_time", mcp.Description("Start time in RFC3339 format, e.g. 2025-01-01T00:00:00Z. Default: 24 hours before end_time. At most 30 days before end_time")),
		mcp.WithString("end_time", mcp.Description("End time in RFC3339 format. Default: now. Later times mean now")),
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
	now := time.Now()
	end, err := optionalTime(request, "end_time", now)
	if err != nil {
		return "", err
	}
	// There are no events yet, and reading more windows than needed would
	// waste requests.
	if end.After(now) {
		end = now
	}
	start, err := optionalTime(request, "start_time", end.Add(-24*time.Hour))
	if err != nil {
		return "", err
	}
	if !start.Before(end) {
		return "", errors.New("start_time must be before end_time and now")
	}
	if end.Sub(start) > maxAuditSpan {
		return "", errors.New("the time range must be at most 30 days")
	}
	// Use whole seconds, as the API does not document if it takes fractions.
	start = start.Truncate(time.Second)
	if t := end.Truncate(time.Second); t.Before(end) {
		end = t.Add(time.Second)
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
	case log.covered.After(start) && !log.enough:
		incomplete = fmt.Sprintf("only %d events of all kinds could be read; narrow the time range", log.read)
	}
	if incomplete != "" {
		if log.covered.Before(end) {
			incomplete += fmt.Sprintf(". Only events before %s UTC may be missing", log.covered.UTC().Format(queryTimeFormat))
		} else {
			incomplete += ". Any may be missing, even the newest"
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
	if log.uncertain > 0 {
		notes = append(notes, fmt.Sprintf("Warning: %s%d other events may match too. Text in them that looks like a secret was redacted, so it was not compared with the filters. Remove the filters to see these events.", atLeast, log.uncertain))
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
	uncertain   int          // events that may match, but have redacted text
	unreadable  int

	covered time.Time // all events since then were read
	enough  bool      // older events are not needed
}

// readAuditLog reads the newest events from start to end. If it fails, it
// returns the events so far with the error.
//
// The API neither filters events nor documents their order. So it is only
// certain that there are no newer events once all pages of a time window were
// read. If there are too many, this reads smaller windows, from the end.
func readAuditLog(ctx context.Context, client *kentik.Client, start, end time.Time, filter auditFilter, limit int) (auditResult, error) {
	r := auditReader{client: client, filter: filter, limit: limit, end: end, seen: make(map[auditKey]bool)}
	r.log.covered = end
	defer func() {
		slices.SortStableFunc(r.log.matches, func(a, b auditEntry) int { return b.time.Compare(a.time) })
	}()

	from := start
	for r.log.covered.After(start) && r.pages < maxAuditPages {
		to := r.log.covered
		length := to.Sub(from)
		w, err := r.readWindow(ctx, from, to)
		if err != nil || w.repeated {
			return r.log, err
		}
		if w.complete {
			r.log.covered = from
			if from.After(start) && r.newerMatches(from) > limit {
				r.log.enough = true
				return r.log, nil
			}
			if w.read <= 2*auditPageSize {
				length *= 2
			}
		} else {
			if length <= time.Second {
				return r.log, nil // cannot get any smaller
			}
			// Judging by the events read, choose a window with few of them.
			share := 0.5
			if w.read > 0 {
				share = min(share, 5*auditPageSize/float64(w.read))
			}
			if w.matches > limit {
				share = min(share, 1.5*float64(limit)/float64(w.matches))
			}
			length /= 2
			if span := w.newest.Sub(w.oldest); span > 0 {
				length = min(length, time.Duration(share*float64(span)))
			}
			length = max(length.Truncate(time.Second), time.Second)
		}
		from = r.log.covered.Add(-length)
		if from.Before(start) {
			from = start
		}
	}
	return r.log, nil
}

// auditKey identifies an event.
type auditKey struct {
	id, time string
	json     string // if it has no ID
	n        int    // counts events with the same JSON
}

type auditReader struct {
	client *kentik.Client
	filter auditFilter
	limit  int
	end    time.Time

	log   auditResult
	seen  map[auditKey]bool // events in log
	pages int
}

// newerMatches counts the matches since t.
func (r *auditReader) newerMatches(t time.Time) int {
	n := 0
	for _, e := range r.log.matches {
		if !e.time.Before(t) {
			n++
		}
	}
	return n
}

// auditWindow describes the events read from a time window.
type auditWindow struct {
	complete       bool // all were read
	repeated       bool // the API returned the same ones repeatedly
	read, matches  int
	oldest, newest time.Time
}

func (r *auditReader) readWindow(ctx context.Context, from, to time.Time) (w auditWindow, err error) {
	params := url.Values{
		"startTime": {from.UTC().Format(time.RFC3339)},
		"endTime":   {to.UTC().Format(time.RFC3339)},
		"limit":     {strconv.Itoa(auditPageSize)},
	}
	if to.Before(r.end) {
		// Overlap with the window after it, as the API might exclude the end.
		params.Set("endTime", to.UTC().Add(time.Second).Format(time.RFC3339))
	}
	seen := make(map[auditKey]bool)            // events in this window
	sameJSON := make(map[string]int)           // counts events without an ID
	tooMany := max(2*r.limit, 2*auditPageSize) // matches to read before a smaller window is better
	offset := 0
	for range maxAuditWindowPages {
		if r.pages >= maxAuditPages {
			return w, nil
		}
		r.pages++
		params.Set("offset", strconv.Itoa(offset))
		data, err := r.client.V6(ctx, "GET", auditPath+"?"+params.Encode(), nil)
		if err != nil {
			return w, err
		}
		var resp struct {
			Events []json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return w, fmt.Errorf("parse audit events: %w", err)
		}
		// A short page may not be the last one, as the API might limit their size.
		if len(resp.Events) == 0 {
			w.complete = true
			return w, nil
		}
		offset += len(resp.Events)

		added := false
		for _, raw := range resp.Events {
			var e auditEvent
			readable := json.Unmarshal(raw, &e) == nil
			k := auditKey{id: strings.Trim(string(e.ID), `"`), time: e.Time}
			if !readable || k.id == "" || k.id == "0" || k.id == "null" {
				sameJSON[string(raw)]++
				k = auditKey{json: string(raw), n: sameJSON[string(raw)]}
			}
			// New events may shift older ones to the next page.
			if seen[k] {
				continue
			}
			seen[k] = true
			added = true
			w.read++

			isNew := !r.seen[k]
			if isNew {
				r.seen[k] = true
				r.log.read++
			}
			if !readable {
				if isNew {
					r.log.unreadable++
				}
				continue
			}
			entry := e.entry()
			if t := entry.time; !t.IsZero() {
				if w.oldest.IsZero() || t.Before(w.oldest) {
					w.oldest = t
				}
				if t.After(w.newest) {
					w.newest = t
				}
			}
			match, uncertain := r.filter.match(e)
			hidden := !r.filter.reads && e.onlyReads()
			if match && !hidden {
				w.matches++
			}
			switch {
			case !isNew:
			case match && hidden:
				r.log.hiddenReads++
			case match:
				r.log.matches = append(r.log.matches, entry)
			case uncertain && !hidden:
				r.log.uncertain++
			}
		}
		if !added {
			w.repeated = true
			return w, nil
		}
		if w.matches > tooMany && to.Sub(from) > time.Second {
			return w, nil
		}
	}
	return w, nil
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
	path := e.Path
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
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
	id := redactPatterns(cmp.Or(e.KentikID, e.UserID))
	if id != "" {
		id = "user ID " + id
	}
	entry := auditEntry{
		user:   cmp.Or(redact(e.Email), redact(e.Generic.Owner), id, "unknown"),
		action: redact(cmp.Or(e.action(), "unknown")),
	}
	entry.time, _ = time.Parse(time.RFC3339, e.Time)

	// Redact the parts, not the whole: a type such as "token" is no secret.
	object := []string{redact(cmp.Or(e.ObjectType, e.Generic.Type)), redact(e.ObjectName)}
	if e.ObjectID != "" {
		object = append(object, "(ID "+redactPatterns(e.ObjectID)+")") // often random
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

// match reports whether e matches f, or else whether that is uncertain because
// text was redacted. Neither depends on that text, so that filters cannot be
// used to guess secrets.
func (f auditFilter) match(e auditEvent) (match, uncertain bool) {
	no, maybe := false, false
	check := func(filter string, texts []string, exact ...string) {
		if filter == "" || slices.ContainsFunc(exact, func(s string) bool { return strings.EqualFold(s, filter) }) {
			return
		}
		altered := false
		for _, s := range texts {
			s = clean(s)
			safe := redact(s)
			if strings.Contains(strings.ToLower(safe), strings.ToLower(filter)) {
				return
			}
			altered = altered || safe != s
		}
		if altered {
			maybe = true
		} else {
			no = true
		}
	}
	check(f.user, []string{e.Email, e.Generic.Owner}, e.KentikID, e.UserID)
	check(f.action, []string{e.action()}, e.Method)
	check(f.object, []string{e.ObjectType, e.Generic.Type, e.ObjectName}, e.ObjectID, e.ParentID)
	return !no && !maybe, !no && maybe
}

const redacted = "[redacted]"

// secretPatterns match text that looks like a credential. What the first group
// matches is kept. Other than that, they rather match too much than too little.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`()-----BEGIN .*`),
	// headers, which may have several values
	regexp.MustCompile(`(?i)(\b(?:set-)?cookie[\\"']*\s*[:=]\s*).+`),
	regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization[\\"']*\s*[:=]\s*).+`),
	// URLs such as https://user:password@example.com, whose password may hold
	// any character, and the query and fragment of URLs
	regexp.MustCompile(`(://)\S*@`),
	regexp.MustCompile(`(/[^\s?]*\?)\S+`),
	regexp.MustCompile(`(\?)[\w.~%-]+=\S*`),
	regexp.MustCompile(`(://[^\s#]*#)\S+`),
	// password=x, "api_token": "x"
	regexp.MustCompile(`(?i)((?:[\w-]*(?:passw(?:or)?d|passphrase|secret|token|(?:api|access|private|auth)[_-]?key|credential|community|cookie|authorization|session[_-]?id)[\w-]*|` +
		`(?:\b|_)(?:pwd|pass|psk|sig|signature|auth)|[a-z](?-i:Pwd|Pass|Psk|Sig|Signature))[\\"']*\s*[:=]\s*)` +
		`(?:"(?:[^"\\]|\\.)*"?\S*|'(?:[^'\\]|\\.)*'?\S*|\\+"[^"]*"?\S*|(?:(?:bearer|basic|token)\s+)?\S+)`),
	regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+)[\w+/=.~-]{8,}`),
	// /reset_password/x
	regexp.MustCompile(`(?i)(/(?:[\w-]*[_-])?(?:token|passw(?:or)?d|secret|reset|invit|activat)[\w-]*/)[^/\s]+`),
	// tokens of other services, and JSON Web Tokens
	regexp.MustCompile(`()\b(?:(?:xox[a-z]-|gh[pousr]_|github_pat_|glpat-|eyJ)[\w.~+/=-]{8,}|AKIA[A-Z0-9]{12,})`),
}

var (
	wordPattern   = regexp.MustCompile(`[\w+=.~-]{16,}`)
	opaquePattern = regexp.MustCompile(`[A-Za-z0-9+=]+`)
)

// redact replaces what looks like a credential in s, including long random
// strings, and puts s on one line.
func redact(s string) string {
	// Unlike interface names such as HundredGigabitEthernet10, random strings
	// alternate between letters and digits.
	return wordPattern.ReplaceAllStringFunc(redactPatterns(s), func(word string) string {
		minLength := 20
		if strings.HasPrefix(word, "sk-") {
			minLength = 12 // more likely to be a key
		}
		for _, run := range opaquePattern.FindAllString(word, -1) {
			changes := 0
			for i := 1; i < len(run); i++ {
				if isDigit(run[i]) != isDigit(run[i-1]) {
					changes++
				}
			}
			if len(run) >= minLength && changes >= 3 {
				return redacted
			}
		}
		return word
	})
}

// redactPatterns is like redact, but keeps random strings, for IDs.
func redactPatterns(s string) string {
	s = clean(s)
	for _, p := range secretPatterns {
		s = p.ReplaceAllString(s, "${1}"+redacted)
	}
	return s
}

// clean puts s on one line, and removes invisible characters, which could hide
// keywords from the patterns, or text from the reader.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.In(r, unicode.Cf, unicode.Co):
			return -1 // dropped, so that they cannot split keywords
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
