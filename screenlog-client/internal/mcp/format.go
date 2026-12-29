package mcp

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/index"
)

// compactOCRText drops empty and duplicate lines (case/whitespace-insensitive)
// and truncates to maxRunes while preserving line order.
func compactOCRText(s string, maxRunes int) (string, bool) {
	deduped := index.MergeDuplicateLines(s)
	if deduped == "" {
		return "", false
	}
	if maxRunes <= 0 || utf8.RuneCountInString(deduped) <= maxRunes {
		return deduped, false
	}
	runes := []rune(deduped)
	cut := maxRunes
	// Prefer breaking cleanly on a newline or space within the last 15% of the budget.
	floor := maxRunes - maxRunes/6
	for i := maxRunes; i >= floor && i > 0; i-- {
		if runes[i-1] == '\n' || runes[i-1] == ' ' {
			cut = i - 1
			break
		}
	}
	return strings.TrimSpace(string(runes[:cut])) + "…", true
}

// compactSummaryLine collapses multiline OCR text into a single deduplicated,
// semicolon-separated summary trimmed to maxRunes.
func compactSummaryLine(s string, maxRunes int) string {
	deduped := index.MergeDuplicateLines(s)
	if deduped == "" {
		return ""
	}
	lines := strings.Split(deduped, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln != "" {
			cleaned = append(cleaned, ln)
		}
	}
	joined := strings.Join(cleaned, "; ")
	if maxRunes <= 0 || utf8.RuneCountInString(joined) <= maxRunes {
		return joined
	}
	runes := []rune(joined)
	cut := maxRunes
	floor := maxRunes - maxRunes/6
	for i := maxRunes; i >= floor && i > 0; i-- {
		if runes[i-1] == ';' || runes[i-1] == ' ' {
			cut = i - 1
			break
		}
	}
	return strings.TrimRight(strings.TrimSpace(string(runes[:cut])), ";") + "…"
}

// extractSnippet collapses whitespace and centers a concise excerpt around the
// first matching query term (supporting both space-delimited and CJK phrases).
func extractSnippet(text, query string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(index.MergeDuplicateLines(text)), " ")
	if cleaned == "" {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = 200
	}
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}

	lowerText := strings.ToLower(cleaned)
	matchPos := -1
	terms := strings.Fields(strings.ToLower(query))
	if q := strings.ToLower(strings.TrimSpace(query)); q != "" {
		terms = append([]string{q}, terms...)
	}
	for _, term := range terms {
		if term == "" {
			continue
		}
		if idx := strings.Index(lowerText, term); idx >= 0 {
			matchPos = utf8.RuneCountInString(lowerText[:idx])
			break
		}
	}
	if matchPos < 0 {
		return strings.TrimSpace(string(runes[:maxRunes])) + "…"
	}

	start := matchPos - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
	}
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + strings.TrimSpace(string(runes[start:end])) + suffix
}

func formatDuration(sec int) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if s > 0 && sec < 600 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%dm", m)
}

func pairPauseEvents(events []index.PauseEventRow, loc *time.Location) []PauseItem {
	if len(events) == 0 {
		return nil
	}
	var out []PauseItem
	var open *index.PauseEventRow
	for i := range events {
		ev := events[i]
		switch ev.State {
		case "paused":
			if open == nil {
				cp := ev
				open = &cp
			} else if ev.Reason != "" && ev.Reason != open.Reason {
				// Close previous paused reason at the transition point and open the new one.
				start := time.UnixMilli(open.TSMs).In(loc)
				end := time.UnixMilli(ev.TSMs).In(loc)
				out = append(out, PauseItem{
					Start:       start.Format("15:04:05"),
					End:         end.Format("15:04:05"),
					DurationSec: max(0, int(end.Sub(start).Seconds())),
					Reason:      open.Reason,
				})
				cp := ev
				open = &cp
			}
		case "resumed":
			if open != nil {
				start := time.UnixMilli(open.TSMs).In(loc)
				end := time.UnixMilli(ev.TSMs).In(loc)
				dur := max(0, int(end.Sub(start).Seconds()))
				out = append(out, PauseItem{
					Start:       start.Format("15:04:05"),
					End:         end.Format("15:04:05"),
					DurationSec: dur,
					Reason:      open.Reason,
				})
				open = nil
			}
		}
	}
	if open != nil {
		start := time.UnixMilli(open.TSMs).In(loc)
		out = append(out, PauseItem{
			Start:  start.Format("15:04:05"),
			End:    "ongoing",
			Reason: open.Reason,
		})
	}
	return out
}

func buildTimelineOutput(
	rawBlocks []contracts.TimelineBlock,
	pauseEvents []index.PauseEventRow,
	date string,
	loc *time.Location,
	maxBlocks int,
	maxSummaryChars int,
) TimelineOutput {
	const maxGap = 120 * time.Second

	var pauseTimes []int64
	for _, ev := range pauseEvents {
		if ev.State == "paused" {
			pauseTimes = append(pauseTimes, ev.TSMs)
		}
	}
	hasPauseBetween := func(aMs, bMs int64) bool {
		for _, p := range pauseTimes {
			if p > aMs && p < bMs {
				return true
			}
		}
		return false
	}

	// Secondary merge pass: collapse adjacent identical (app, window) blocks
	// that were split only by transient state or upstream formatting.
	merged := make([]contracts.TimelineBlock, 0, len(rawBlocks))
	for _, b := range rawBlocks {
		if len(merged) > 0 {
			prev := &merged[len(merged)-1]
			if prev.AppName == b.AppName && prev.WindowTitle == b.WindowTitle &&
				b.StartTime.Sub(prev.EndTime) <= maxGap &&
				!hasPauseBetween(prev.EndTime.UnixMilli(), b.StartTime.UnixMilli()) {
				prev.EndTime = b.EndTime
				prev.DurationSec = max(1, int(prev.EndTime.Sub(prev.StartTime).Seconds()))
				prev.FrameCount += b.FrameCount
				if b.SummaryText != "" {
					prev.SummaryText = index.MergeDuplicateLines(prev.SummaryText, b.SummaryText)
				}
				continue
			}
		}
		cp := b
		cp.StartTime = b.StartTime.In(loc)
		cp.EndTime = b.EndTime.In(loc)
		if cp.DurationSec < 1 {
			cp.DurationSec = max(1, int(cp.EndTime.Sub(cp.StartTime).Seconds()))
		}
		merged = append(merged, cp)
	}

	totalActive := 0
	appDur := make(map[string]int)
	for _, b := range merged {
		totalActive += b.DurationSec
		app := b.AppName
		if app == "" {
			app = "(unknown)"
		}
		appDur[app] += b.DurationSec
	}

	appTotals := make([]AppTotal, 0, len(appDur))
	for app, dur := range appDur {
		appTotals = append(appTotals, AppTotal{
			App:         app,
			DurationSec: dur,
			Duration:    formatDuration(dur),
		})
	}
	sort.Slice(appTotals, func(i, j int) bool {
		if appTotals[i].DurationSec != appTotals[j].DurationSec {
			return appTotals[i].DurationSec > appTotals[j].DurationSec
		}
		return appTotals[i].App < appTotals[j].App
	})

	truncated := false
	// If the day exceeds maxBlocks, first collapse consecutive same-app blocks
	// (still respecting pause boundaries and maxGap), then keep the longest blocks
	// in chronological order so the AI sees activity across the entire day.
	if maxBlocks > 0 && len(merged) > maxBlocks {
		collapsed := make([]contracts.TimelineBlock, 0, len(merged))
		for _, b := range merged {
			if len(collapsed) > 0 {
				prev := &collapsed[len(collapsed)-1]
				if prev.AppName == b.AppName &&
					b.StartTime.Sub(prev.EndTime) <= maxGap &&
					!hasPauseBetween(prev.EndTime.UnixMilli(), b.StartTime.UnixMilli()) {
					prev.EndTime = b.EndTime
					prev.DurationSec = max(1, int(prev.EndTime.Sub(prev.StartTime).Seconds()))
					prev.FrameCount += b.FrameCount
					if b.WindowTitle != "" && prev.WindowTitle != b.WindowTitle && !strings.Contains(prev.WindowTitle, b.WindowTitle) {
						prev.WindowTitle = prev.WindowTitle + " / " + b.WindowTitle
					}
					if b.SummaryText != "" {
						prev.SummaryText = index.MergeDuplicateLines(prev.SummaryText, b.SummaryText)
					}
					continue
				}
			}
			collapsed = append(collapsed, b)
		}
		merged = collapsed
	}

	if maxBlocks > 0 && len(merged) > maxBlocks {
		truncated = true
		type indexed struct {
			idx int
			dur int
		}
		order := make([]indexed, len(merged))
		for i, b := range merged {
			order[i] = indexed{idx: i, dur: b.DurationSec}
		}
		sort.Slice(order, func(i, j int) bool {
			if order[i].dur != order[j].dur {
				return order[i].dur > order[j].dur
			}
			return order[i].idx < order[j].idx
		})
		keep := make(map[int]bool, maxBlocks)
		for i := 0; i < maxBlocks; i++ {
			keep[order[i].idx] = true
		}
		filtered := make([]contracts.TimelineBlock, 0, maxBlocks)
		for i, b := range merged {
			if keep[i] {
				filtered = append(filtered, b)
			}
		}
		merged = filtered
	}

	items := make([]TimelineItem, 0, len(merged))
	for _, b := range merged {
		items = append(items, TimelineItem{
			Start:       b.StartTime.Format("15:04:05"),
			End:         b.EndTime.Format("15:04:05"),
			DurationSec: b.DurationSec,
			Duration:    formatDuration(b.DurationSec),
			App:         b.AppName,
			Window:      b.WindowTitle,
			Frames:      b.FrameCount,
			Summary:     compactSummaryLine(b.SummaryText, maxSummaryChars),
		})
	}

	return TimelineOutput{
		Date:           date,
		Timezone:       loc.String(),
		TotalActiveSec: totalActive,
		TotalActive:    formatDuration(totalActive),
		BlockCount:     len(items),
		Truncated:      truncated,
		AppTotals:      appTotals,
		Blocks:         items,
		Pauses:         pairPauseEvents(pauseEvents, loc),
	}
}

func formatMomentText(out MomentOutput) string {
	if !out.Found {
		return fmt.Sprintf("No recorded screen activity within ±%ds of %s.", out.WindowSec, out.RequestedTime)
	}
	var b strings.Builder
	delta := ""
	if out.OffsetSec != 0 {
		delta = fmt.Sprintf(" (%+ds)", out.OffsetSec)
	}
	fmt.Fprintf(&b, "%s%s | %s", out.Time, delta, nonEmpty(out.App, "(unknown app)"))
	if out.Window != "" {
		fmt.Fprintf(&b, " — %s", out.Window)
	}
	if out.OCRText != "" {
		b.WriteByte('\n')
		b.WriteString(out.OCRText)
		if out.Truncated {
			b.WriteString("\n[truncated]")
		}
	} else {
		b.WriteString("\n[no OCR text]")
	}
	return b.String()
}

func formatSearchText(out SearchOutput) string {
	if len(out.Items) == 0 {
		return fmt.Sprintf("No matches found for %q.", out.Query)
	}
	var b strings.Builder
	more := ""
	if out.HasMore {
		more = "+"
	}
	fmt.Fprintf(&b, "Found %d%s match(es) for %q:\n", out.Total, more, out.Query)
	for i, it := range out.Items {
		span := it.Time
		if it.EndTime != "" {
			span = fmt.Sprintf("%s–%s", it.Time, shortEndTime(it.Time, it.EndTime))
		}
		rep := ""
		if it.RepeatCount > 1 {
			rep = fmt.Sprintf(" (×%d)", it.RepeatCount)
		}
		appTitle := nonEmpty(it.App, "(unknown)")
		if it.Window != "" {
			appTitle += " — " + it.Window
		}
		fmt.Fprintf(&b, "%d. %s%s [%s]", i+1, span, rep, appTitle)
		if it.Snippet != "" {
			fmt.Fprintf(&b, " %s", it.Snippet)
		}
		if i < len(out.Items)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func shortEndTime(startRFC, endRFC string) string {
	s, err1 := time.Parse(time.RFC3339, startRFC)
	e, err2 := time.Parse(time.RFC3339, endRFC)
	if err1 == nil && err2 == nil && s.Format("2006-01-02") == e.Format("2006-01-02") {
		return e.Format("15:04:05")
	}
	return endRFC
}

func formatTimelineText(out TimelineOutput) string {
	if len(out.Blocks) == 0 && len(out.Pauses) == 0 {
		return fmt.Sprintf("No recorded activity on %s (%s).", out.Date, out.Timezone)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Timeline %s (%s) — active %s, %d block(s)", out.Date, out.Timezone, out.TotalActive, out.BlockCount)
	if out.Truncated {
		b.WriteString(" [trimmed to longest blocks]")
	}
	if len(out.AppTotals) > 0 {
		b.WriteString("\nBy app: ")
		parts := make([]string, 0, min(len(out.AppTotals), 8))
		for i, a := range out.AppTotals {
			if i >= 8 {
				parts = append(parts, fmt.Sprintf("+%d more", len(out.AppTotals)-8))
				break
			}
			parts = append(parts, fmt.Sprintf("%s %s", a.App, a.Duration))
		}
		b.WriteString(strings.Join(parts, ", "))
	}

	// Merge blocks and pauses chronologically for easy reading.
	type entry struct {
		sortKey string
		line    string
	}
	entries := make([]entry, 0, len(out.Blocks)+len(out.Pauses))
	for _, blk := range out.Blocks {
		appTitle := nonEmpty(blk.App, "(unknown)")
		if blk.Window != "" {
			appTitle += " — " + blk.Window
		}
		line := fmt.Sprintf("- %s–%s (%s, %df) %s", blk.Start, blk.End, blk.Duration, blk.Frames, appTitle)
		if blk.Summary != "" {
			line += " | " + blk.Summary
		}
		entries = append(entries, entry{sortKey: blk.Start, line: line})
	}
	for _, p := range out.Pauses {
		reason := nonEmpty(p.Reason, "paused")
		dur := ""
		if p.DurationSec > 0 {
			dur = " (" + formatDuration(p.DurationSec) + ")"
		}
		line := fmt.Sprintf("- %s–%s%s [paused: %s]", p.Start, p.End, dur, reason)
		entries = append(entries, entry{sortKey: p.Start, line: line})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].sortKey < entries[j].sortKey
	})
	for _, e := range entries {
		b.WriteByte('\n')
		b.WriteString(e.line)
	}
	return b.String()
}

func formatStatusText(out StatusOutput) string {
	if !out.Initialized {
		return "ScreenLog index is not initialized yet (no recordings found)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ScreenLog ready: %d segments, %d frames (%d unique OCR texts, %d dupes merged, %d pending OCR), %d upload(s) queued",
		out.SegmentCount, out.FrameCount, out.UniqueOCRTexts, out.MergedDupFrames, out.PendingOCRCount, out.UploadQueueDepth)
	if out.PayloadBytes > 0 || out.DiskCapBytes > 0 {
		fmt.Fprintf(&b, ", %.1f MiB / %.1f MiB cap", float64(out.PayloadBytes)/(1024*1024), float64(out.DiskCapBytes)/(1024*1024))
	}
	if out.RetentionDays > 0 {
		fmt.Fprintf(&b, ", retention %dd", out.RetentionDays)
	}
	if out.OCRMode != "" {
		fmt.Fprintf(&b, ", ocr=%s", out.OCRMode)
	}
	return b.String()
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
