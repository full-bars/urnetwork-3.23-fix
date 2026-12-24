package urnettools

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Classes of a platform answer, in the order they are shown.
const (
	doctorClassHeld    = "held_back"
	doctorClassWait    = "still_measured"
	doctorClassFine    = "nothing_wrong"
	doctorClassUnclear = "unclear"
)

type doctorPlatformCause struct {
	class  string
	code   string // the platform's reason_code, "" for the doctor's own causes
	short  string // for the verdict line
	line   string
	action string
}

// The platform's refusal for a client it does not list in this network.
const doctorPlatformNotFoundMessage = "Provider client not found in this network."

// doctorPlatformCauses has one entry per answer. A key is the platform's
// reason or reason_code (model/provider_status_model.go in the server), or one
// of the doctor's own: not_found, not_offered, offered, offers_unknown,
// incomplete and unknown_reason.
var doctorPlatformCauses = map[string]doctorPlatformCause{
	"not_found": {doctorClassHeld, "", "the platform does not list them as providers",
		"The platform does not list this proxy as a provider of your account.",
		"Restart the provider so the proxies register again, then check in 10 minutes."},
	"not_providing": {doctorClassHeld, "not_providing", "they are not set to provide",
		"The platform has it as not providing.",
		"Restart the provider so it registers again."},
	"not_connected": {doctorClassHeld, "not_connected", "the platform sees them as offline",
		"It is up on this box, but the platform sees no connection from it.",
		"Look for auth or client limit lines in 'urnet-tools logs'. If there are none, restart the provider."},
	"location_invalid": {doctorClassHeld, "location_invalid", "their exit address changes or has no known location",
		"The proxy exits from more than one address, or from a place the platform does not know.",
		"Use proxies with one fixed exit address. Ask the vendor for sticky or static ones."},
	"network_only": {doctorClassHeld, "network_only", "they serve only your own devices",
		"It provides only to your own network, not to the public.",
		"Start the provider in its normal public mode."},
	"reliability_low": {doctorClassHeld, "reliability_low", "they drop too often",
		"It was connected too little in the last hour to be offered.",
		"Avoid restarts and replace proxies that keep dropping ('urnet-tools proxy health')."},
	"withheld": {doctorClassHeld, "withheld", "the platform does not accept these connections",
		"The platform does not accept this connection right now. It never says which check decides that.",
		"Nothing on this box is known to fix it. If it lasts for days, use other proxies or ask support."},
	"egress_failing": {doctorClassHeld, "egress_failing", "too many test sites fail to load through them",
		"Too many of the platform's test sites fail to load through it, so it is offered only as a reserve.",
		"Load a few https sites through one of these proxies. If some fail, the vendor filters or drops them: replace them."},
	"egress_low_success": {doctorClassHeld, "egress_failing", "too many test sites fail to load through them",
		"Too many of the platform's test sites fail to load through it, so it is not offered.",
		"Load a few https sites through one of these proxies. If they fail, replace the proxies."},
	"egress_no_success": {doctorClassHeld, "egress_failing", "no test site loads through them",
		"No test site of the platform loaded through it in the last 8 hours, so it is not offered.",
		"Load any https site through one of these proxies. If that fails too, the proxy is dead or filtered: replace it."},
	"not_modern": {doctorClassHeld, "not_modern", "the platform has not confirmed a current provider version",
		"The platform has not confirmed that it runs a current provider version.",
		"Run 'urnet-tools update', then wait for the next platform test."},
	"slow": {doctorClassHeld, "slow", "they measured too slow",
		"It measured slower than clients need, so it is offered much less often.",
		"Compare with a direct speed test. If only the proxies are slow, use faster ones or run fewer on this box."},

	"warming_up": {doctorClassWait, "warming_up", "the platform is still measuring them",
		"The platform is still measuring it.",
		"Leave it running and check again in a few hours."},
	"reliability_warming_up": {doctorClassWait, "warming_up", "they have not been online long enough yet",
		"It is steady, but has not been online long enough yet. This takes about 8 hours after a fresh start.",
		"Leave it running. Every restart starts this wait again."},
	"egress_unprobed": {doctorClassWait, "warming_up", "the platform has not tested them yet",
		"The platform has not run its site test on it yet. Until then it is only a reserve.",
		"Leave it running and check again in a few hours."},
	"egress_warming_up": {doctorClassWait, "warming_up", "they need more passed tests",
		"It passes the site tests so far, but needs more of them.",
		"Leave it running and check again in a few hours."},
	"speed_test_missing": {doctorClassWait, "warming_up", "they have no speed test yet",
		"It has no finished speed test yet, so it is offered much less often.",
		"Leave it running and check again in a few hours."},

	"not_offered": {doctorClassFine, "", "ready, but not shown to a client in the last hour",
		"Ready and accepted, but not shown to any client in the last hour.",
		"Nothing to fix. Leave it running."},
	"offered": {doctorClassFine, "", "shown to clients, but not used",
		"Ready and shown to clients in the last hour, but none sent billable traffic through it.",
		"Nothing to fix. If it stays at zero for days, compare its country and speed with proxies that earn."},
	"offers_unknown": {doctorClassFine, "", "ready, offers unknown",
		"Ready and accepted. The platform did not say if it was shown to clients.",
		"Nothing to fix. Check again later."},

	"incomplete": {doctorClassUnclear, "", "the answer was incomplete",
		"The platform names no problem, but its answer was incomplete.",
		"Check again later."},
	"unknown_reason": {doctorClassUnclear, "", "the platform gave a reason this version does not know",
		"The platform gave a reason this version does not know.",
		"Run 'urnet-tools update', then check again."},
}

// classifyDoctorPlatformStatus turns one status into a cause. The detailed
// reason is used only when it fits the reason_code, which is the stable field.
func classifyDoctorPlatformStatus(status doctorPlatformProviderStatus) (cause string, offers int64) {
	code := strings.TrimSpace(status.ReasonCode)
	if code == "none" {
		pass, missing := doctorPlatformAdmissionPasses(status.Admission)
		offers, known := doctorPlatformAppearanceSum(status.Appearances)
		switch {
		case missing || !pass:
			return "incomplete", 0
		case !known:
			return "offers_unknown", 0
		case offers > 0:
			return "offered", offers
		default:
			return "not_offered", 0
		}
	}
	if c, ok := doctorPlatformCauses[status.Reason]; ok && c.code != "" && c.code == code {
		return status.Reason, 0
	}
	if c, ok := doctorPlatformCauses[code]; ok && c.code == code {
		return code, 0
	}
	return "unknown_reason", 0
}

const (
	doctorCauseExamples = 5
	doctorCauseGroups   = 3
)

// summarizeDoctorAnswers groups the known answers by cause, worst class first.
func summarizeDoctorAnswers(p *ProxyDoctorPlatform, candidates []doctorPlatformCandidate, answers map[string]doctorPlatformAnswer, listAll bool) {
	groups := map[string]*ProxyDoctorGroup{}
	causes := map[string]*ProxyDoctorCause{}
	causeGroups := map[string]map[string]int{}
	var oldest, newest time.Time
	sorted := append([]doctorPlatformCandidate(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].id < sorted[j].id })
	for _, c := range sorted {
		g := groups[c.groupKey()]
		if g == nil {
			g = &ProxyDoctorGroup{Kind: c.groupKind, Label: c.groupLabel}
			groups[c.groupKey()] = g
		}
		g.Idle++
		a, ok := answers[c.memoryKey]
		if !ok {
			continue
		}
		g.Checked++
		p.CheckedCount++
		if oldest.IsZero() || a.At.Before(oldest) {
			oldest = a.At
		}
		if a.At.After(newest) {
			newest = a.At
		}
		cause := causes[a.Cause]
		if cause == nil {
			info := doctorPlatformCauses[a.Cause]
			cause = &ProxyDoctorCause{Class: info.class, Cause: a.Cause, Line: info.line, Action: info.action}
			causes[a.Cause] = cause
			causeGroups[a.Cause] = map[string]int{}
		}
		cause.Count++
		causeGroups[a.Cause][c.groupKey()]++
		if len(cause.Examples) < doctorCauseExamples {
			cause.Examples = append(cause.Examples, c.proxy)
		}
		if listAll {
			p.Proxies = append(p.Proxies, ProxyDoctorPlatformProxy{
				Proxy: c.proxy, Cause: a.Cause, Offers: a.Offers, CheckedAt: a.At.UTC().Format(time.RFC3339),
			})
		}
	}
	p.NotCheckedCount = p.IdleCount - p.CheckedCount
	if p.CheckedCount > 0 {
		p.Status = "checked"
		p.OldestAnswerAt = oldest.UTC().Format(time.RFC3339)
		p.NewestAnswerAt = newest.UTC().Format(time.RFC3339)
	}
	for _, g := range groups {
		p.Groups = append(p.Groups, *g)
	}
	sortDoctorGroups(p.Groups, func(g ProxyDoctorGroup) int { return g.Idle })
	for name, cause := range causes {
		for key, n := range causeGroups[name] {
			g := *groups[key]
			g.Checked = n
			cause.Groups = append(cause.Groups, g)
		}
		sortDoctorGroups(cause.Groups, func(g ProxyDoctorGroup) int { return g.Checked })
		p.Causes = append(p.Causes, *cause)
	}
	rank := map[string]int{doctorClassHeld: 0, doctorClassWait: 1, doctorClassFine: 2, doctorClassUnclear: 3}
	sort.Slice(p.Causes, func(i, j int) bool {
		a, b := p.Causes[i], p.Causes[j]
		if a.Class != b.Class {
			return rank[a.Class] < rank[b.Class]
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Cause < b.Cause
	})
}

func sortDoctorGroups(groups []ProxyDoctorGroup, size func(ProxyDoctorGroup) int) {
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if size(a) != size(b) {
			return size(a) > size(b)
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Label < b.Label
	})
}

// ProxyDoctorVerdict is the short answer: is something wrong, where, and what
// to do next. Status is one of local_problem, platform_reason, still_measured,
// nothing_wrong, earning and unknown.
type ProxyDoctorVerdict struct {
	Status string `json:"status"`
	Text   string `json:"text"`
	Next   string `json:"next"`
}

func proxyDoctorVerdict(r *ProxyDoctorReport) ProxyDoctorVerdict {
	t, p := r.Traffic, r.Platform
	switch {
	case r.ProviderRunning != nil && !*r.ProviderRunning:
		return ProxyDoctorVerdict{"local_problem", "Local problem. The provider is not running, so no proxy can earn.", "Start it with 'urnet-tools start'."}
	case r.RunningCount == 0 && r.CachedNotRunning == 0:
		return ProxyDoctorVerdict{"local_problem", "No proxies are loaded, so there is nothing to diagnose.", "Add some with 'urnet-tools proxy add <file>', or start the provider if it is stopped."}
	case r.RunningCount == 0:
		return ProxyDoctorVerdict{"local_problem", fmt.Sprintf("Local problem. None of the %s is running.", doctorCountPhrase(r.CachedNotRunning, "known proxy", "known proxies")), "Read the warnings and the reasons under 'Cached URL proxies not running' below."}
	case r.UpCount == 0:
		return ProxyDoctorVerdict{"local_problem", fmt.Sprintf("Local problem. None of the %s is up.", doctorCountPhrase(r.RunningCount, "running proxy", "running proxies")), "Read the reasons under 'Running proxies not up' below."}
	case t.Status != "known":
		return ProxyDoctorVerdict{"unknown", fmt.Sprintf("Cannot tell yet if your proxies earn: %s.", t.Note), "Run this again in 15 minutes."}
	case p == nil && t.EarningCount == 0:
		return ProxyDoctorVerdict{"unknown", "Cannot tell if your proxies earn: the provider has no traffic record for any of them.", "Run this again in 15 minutes."}
	case p == nil && t.UnknownCount > 0:
		return ProxyDoctorVerdict{"unknown", fmt.Sprintf("Cannot tell if all your proxies earn: %s moved billable traffic and %s no traffic record yet.",
			doctorCountPhrase(t.EarningCount, "up proxy", "up proxies"),
			doctorCountPhrase(t.UnknownCount, "up proxy has", "up proxies have")), "Run this again in 15 minutes."}
	case p == nil:
		v := ProxyDoctorVerdict{"earning", fmt.Sprintf("All fine. All %s moved billable traffic%s.", doctorCountPhrase(t.EarningCount, "up proxy with a traffic record", "up proxies with a traffic record"), doctorSince(t)), "Nothing to do."}
		if len(r.Warnings) > 0 || r.NotUpCount > 0 {
			v.Text = strings.Replace(v.Text, "All fine. All", "Traffic is fine. All", 1)
			v.Next = "Read the warnings and the proxies that are not up below."
		}
		return v
	}

	idle := fmt.Sprintf("%d of %d up proxies have no billable traffic%s.", t.IdleCount, t.UpCount, doctorSince(t))
	if t.UnknownCount > 0 {
		idle += fmt.Sprintf(" %s no traffic record yet.", doctorCountPhrase(t.UnknownCount, "up proxy has", "up proxies have"))
	}
	if r.NotUpCount > 0 {
		idle += fmt.Sprintf(" %s not up, see below.", doctorCountPhrase(r.NotUpCount, "more is", "more are"))
	}
	if p.CheckedCount == 0 {
		next := "Run this again later."
		switch {
		case p.Note != "":
			next = "Fix that first, then run this again."
		case p.StoppedReason == "saved_answers_only":
			next = "Run 'urnet-tools proxy doctor' in a terminal, which asks the platform."
		case p.StoppedReason == "login_refused":
			next = "Sign the provider in again, then run this again."
		case p.NextCheckAt != "":
			next = fmt.Sprintf("Run this again after %s.", p.NextCheckAt)
		}
		return ProxyDoctorVerdict{"unknown", idle + " Why is not known: " + doctorPlatformWhyStopped(p) + ".", next}
	}

	counts := map[string]int{}
	lead := map[string]ProxyDoctorCause{}
	for _, c := range p.Causes {
		if counts[c.Class] == 0 {
			lead[c.Class] = c
		}
		counts[c.Class] += c.Count
	}
	of := fmt.Sprintf("the %d checked", p.CheckedCount)
	if p.NotCheckedCount == 0 {
		of = fmt.Sprintf("the %d idle ones", p.CheckedCount)
	}
	held, wait, fine := counts[doctorClassHeld], counts[doctorClassWait], counts[doctorClassFine]
	// Older saved answers must state their age, so a stale cause does not read
	// as the platform's answer right now.
	age := doctorAnswerAge(p, r.Time)
	// Speak about the largest class, and never hide a held back proxy.
	unclear := counts[doctorClassUnclear]
	switch {
	case unclear > held && unclear > wait && unclear > fine:
		return ProxyDoctorVerdict{"unknown", idle + " The platform gave no clear reason for most." + doctorAlsoHeld(held) + age, lead[doctorClassUnclear].Action}
	case held > 0 && held >= wait && held >= fine:
		c := lead[doctorClassHeld]
		return ProxyDoctorVerdict{"platform_reason", fmt.Sprintf("%s The platform holds back %d of %s. Main reason: %s (%d).%s", idle, held, of, doctorPlatformCauses[c.Cause].short, c.Count, age), c.Action}
	case wait > 0 && wait >= fine:
		c := lead[doctorClassWait]
		return ProxyDoctorVerdict{"still_measured", fmt.Sprintf("%s No fault found for most: %d of %s are still being measured by the platform.%s%s", idle, wait, of, doctorAlsoHeld(held), age), c.Action}
	case fine > 0:
		next := "Nothing to fix. Leave them running and check again tomorrow."
		if held > 0 {
			next = "Look at the held back ones below. The others need nothing."
		}
		return ProxyDoctorVerdict{"nothing_wrong", fmt.Sprintf("%s Nothing found wrong with %d of %s: they are ready and accepted. Earnings now depend on client demand, which cannot be seen from here.%s%s", idle, fine, of, doctorAlsoHeld(held), age), next}
	default:
		return ProxyDoctorVerdict{"unknown", idle + " The platform gave no clear reason." + age, lead[doctorClassUnclear].Action}
	}
}

// doctorAnswerAge names how old the newest saved platform answer is when it
// is past the 5 minute cache, so a verdict never presents stale causes as now.
func doctorAnswerAge(p *ProxyDoctorPlatform, nowText string) string {
	if p == nil || p.NewestAnswerAt == "" {
		return ""
	}
	newest, err := time.Parse(time.RFC3339, p.NewestAnswerAt)
	if err != nil {
		return ""
	}
	now, err := time.Parse(time.RFC3339, nowText)
	if err != nil {
		return ""
	}
	age := now.Sub(newest)
	if age <= proxyDoctorPlatformCacheTTL {
		// one fresh answer must not pass the older ones off as current
		oldest, err := time.Parse(time.RFC3339, p.OldestAnswerAt)
		if err != nil || now.Sub(oldest) <= proxyDoctorPlatformCacheTTL {
			return ""
		}
		return fmt.Sprintf(" Some platform answers are %s old.", strings.TrimSuffix(formatDuration(now.Sub(oldest)), " ago"))
	}
	return fmt.Sprintf(" The newest platform answer was %s.", formatDuration(age))
}

func doctorAlsoHeld(held int) string {
	if held == 0 {
		return ""
	}
	return fmt.Sprintf(" It holds back %d.", held)
}

func doctorSince(t *ProxyDoctorTraffic) string {
	if t.CountingFor == "" {
		return " since the provider started"
	}
	return fmt.Sprintf(" since the provider started %s ago", t.CountingFor)
}

// doctorPlatformWhyStopped says why no more proxies were asked, as the end of
// a sentence.
func doctorPlatformWhyStopped(p *ProxyDoctorPlatform) string {
	if p.Note != "" {
		return p.Note
	}
	switch p.StoppedReason {
	case "same_answer":
		return "the check stopped early because nearly all answers were the same"
	case "run_limit":
		return fmt.Sprintf("a run sends at most %d requests in 5 minutes, one for the account and the rest proxies, to go easy on the platform", proxyDoctorPlatformMaxRequests)
	case "asked_recently":
		return "the platform was asked less than 5 minutes ago, so saved answers are shown"
	case "saved_answers_only":
		return "--json and output that is not a terminal show saved answers only"
	case "throttled":
		return "the platform asked for a pause"
	case "interrupted":
		return "the check was stopped with Ctrl-C or SIGTERM"
	case "login_refused":
		return "the platform refused the provider's login"
	case "refused":
		return "the platform refused the question, it may not offer this check"
	case "repeated_errors":
		return "the platform failed to answer 3 times in a row"
	case "unreachable":
		return "the platform could not be reached"
	default:
		return "the platform did not answer for these"
	}
}

// writeProxyDoctorFindings writes the part an operator reads first.
func writeProxyDoctorFindings(out io.Writer, r *ProxyDoctorReport) {
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Verdict: %s\n", r.Verdict.Text)
	fmt.Fprintf(out, "Do next: %s\n", r.Verdict.Next)

	if len(r.Warnings) > 0 {
		fmt.Fprintln(out)
		for _, w := range r.Warnings {
			fmt.Fprintf(out, "warning: %s\n", w)
		}
	}

	t := r.Traffic
	fmt.Fprintln(out)
	if t.Status != "known" {
		fmt.Fprintf(out, "Billable traffic of the %d up proxies: unknown, %s\n", t.UpCount, t.Note)
	} else {
		fmt.Fprintf(out, "Billable traffic%s (counters from %s):\n", doctorSince(t), t.SnapshotAt)
		fmt.Fprintf(out, "  %d up: %d with traffic, %d idle (0 bytes)", t.UpCount, t.EarningCount, t.IdleCount)
		if t.UnknownCount > 0 {
			fmt.Fprintf(out, ", %d with no traffic record", t.UnknownCount)
		}
		fmt.Fprintln(out)
	}
	if r.Platform != nil {
		writeProxyDoctorPlatform(out, r.Platform)
	}
}

var doctorClassHeadings = []struct{ class, heading string }{
	{doctorClassHeld, "Held back, the platform says why"},
	{doctorClassWait, "Still being measured, wait"},
	{doctorClassFine, "Nothing found wrong"},
	{doctorClassUnclear, "No clear answer"},
}

func writeProxyDoctorPlatform(out io.Writer, p *ProxyDoctorPlatform) {
	fmt.Fprintln(out)
	fmt.Fprint(out, "Platform check")
	if p.APIHost != "" {
		fmt.Fprintf(out, " (%s)", p.APIHost)
	}
	fmt.Fprintf(out, ": %d of %d idle proxies checked", p.CheckedCount, p.IdleCount)
	if p.CheckedCount > 0 {
		fmt.Fprintf(out, ", answers from %s to %s", p.OldestAnswerAt, p.NewestAnswerAt)
	}
	fmt.Fprintln(out)

	for _, h := range doctorClassHeadings {
		shown := false
		for _, c := range p.Causes {
			if c.Class != h.class {
				continue
			}
			if !shown {
				fmt.Fprintf(out, "  %s:\n", h.heading)
				shown = true
			}
			fmt.Fprintf(out, "    %d x %s\n", c.Count, c.Line)
			fmt.Fprintf(out, "        Do:      %s\n", c.Action)
			fmt.Fprintf(out, "        Where:   %s\n", doctorGroupList(c.Groups, func(g ProxyDoctorGroup) string {
				return fmt.Sprintf("%s %s (%d)", g.Kind, g.Label, g.Checked)
			}))
			proxies := strings.Join(c.Examples, ", ")
			if more := c.Count - len(c.Examples); more > 0 {
				proxies += fmt.Sprintf(" and %d more", more)
			}
			fmt.Fprintf(out, "        Proxies: %s\n", proxies)
		}
	}

	if p.NotCheckedCount > 0 {
		fmt.Fprintf(out, "  Not checked: %d\n", p.NotCheckedCount)
		noIdentity := p.NoIdentityCount + p.NetworkMismatchCount + p.DuplicateIdentityCount
		if left := p.NotCheckedCount - noIdentity; left > 0 {
			fmt.Fprintf(out, "    %d not asked yet: %s.\n", left, doctorPlatformWhyStopped(p))
			var missing []ProxyDoctorGroup
			for _, g := range p.Groups {
				if g.Checked == 0 {
					missing = append(missing, g)
				}
			}
			if p.CheckedCount > 0 && len(missing) > 0 {
				fmt.Fprintf(out, "    No answer at all yet for: %s\n", doctorGroupList(missing, func(g ProxyDoctorGroup) string {
					return fmt.Sprintf("%s %s (%d)", g.Kind, g.Label, g.Idle)
				}))
			}
			if p.StoppedReason != "saved_answers_only" && p.StoppedReason != "login_refused" && p.Note == "" {
				when := "now"
				if p.NextCheckAt != "" {
					when = "after " + p.NextCheckAt
				}
				fmt.Fprintf(out, "    Run this again %s to go on. Answers are kept for 6 hours.\n", when)
			}
		}
		if p.NoIdentityCount > 0 {
			fmt.Fprintf(out, "    %d with no saved client identity, so they cannot be asked about.\n", p.NoIdentityCount)
		}
		if p.NetworkMismatchCount > 0 {
			fmt.Fprintf(out, "    %d with an identity of another account. A provider restart renews them.\n", p.NetworkMismatchCount)
		}
		if p.DuplicateIdentityCount > 0 {
			fmt.Fprintf(out, "    %d share an identity with a proxy that is counted already.\n", p.DuplicateIdentityCount)
		}
	} else if p.StoppedReason == "asked_recently" || p.StoppedReason == "saved_answers_only" {
		fmt.Fprintf(out, "  Note: %s.\n", doctorPlatformWhyStopped(p))
	}
	if failed := p.RefusedCount + p.TimeoutCount + p.ErrorCount; failed > 0 {
		fmt.Fprintf(out, "  Requests that failed: %d (%d refused, %d timed out, %d errors)\n", failed, p.RefusedCount, p.TimeoutCount, p.ErrorCount)
	}
	if n := p.Network; n != nil && n.Epoch > 0 {
		atLeast := ""
		if n.LowerBound {
			atLeast = "at least "
		}
		fmt.Fprintf(out, "  Your whole account: the last settled epoch (%d) counted %s%s of billable traffic.\n", n.Epoch, atLeast, formatBytes(float64(n.UsageByteCount)))
	}
	if p.CheckedCount > 0 {
		fmt.Fprintln(out, "  What cannot be known from here:")
		fmt.Fprintln(out, "    How many clients want a proxy in these places. The platform does not publish it.")
		if p.NotCheckedCount > 0 {
			fmt.Fprintf(out, "    Whether the %d proxies not checked have the same reasons.\n", p.NotCheckedCount)
		}
	}
}

func doctorGroupList(groups []ProxyDoctorGroup, text func(ProxyDoctorGroup) string) string {
	var parts []string
	for i, g := range groups {
		if i == doctorCauseGroups {
			parts = append(parts, fmt.Sprintf("and %d more places", len(groups)-i))
			break
		}
		parts = append(parts, text(g))
	}
	return strings.Join(parts, ", ")
}
