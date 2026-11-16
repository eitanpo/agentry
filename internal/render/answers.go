package render

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/eitanpo/agentry/internal/search"
)

// AnswerRow is one row `agentry ask` prints: the answer, the turns it covers,
// and — on a form ranging over sessions — the session it came from, drawn as
// the `search` row draws it.
type AnswerRow struct {
	// Answer is the answer as printed: "yes 0.93", "no 0.12", a bare probability
	// for a turn, "edit 0.70" for a choice, or "refused: over size".
	Answer string
	// Span is the turns it covers, "turn 12" or "turns 9–16", with any mark such
	// as "crosses compaction" after it. Empty where nothing was found.
	Span string
	// Session is the session's row; a zero value is the one-session form, which
	// prints no session columns.
	Session search.Match
	// Yes marks an answer the caller is looking for, drawn brighter than the rest.
	Yes bool
}

// Answers writes the rows in the order given. The answer leads because it is
// what the row is read for; the session columns are the search row's, in its
// order and colors, with the id last, so a reader moving between `search turn`
// and `ask turn` learns one row.
func Answers(w io.Writer, rows []AnswerRow, color bool, width int, keepTail bool) error {
	if width <= 0 {
		width = fallbackWidth
	}
	if !color {
		lipgloss.SetColorProfile(termenv.Ascii)
	}
	r := &renderer{opts: Options{Color: color}}
	r.initStyles()

	answerW, spanW := 0, 0
	var matches []search.Match
	for _, row := range rows {
		answerW = max(answerW, utf8.RuneCountInString(row.Answer))
		spanW = max(spanW, utf8.RuneCountInString(row.Span))
		if row.Session.Session != "" {
			matches = append(matches, row.Session)
		}
	}
	lead := answerW + len(matchGap) + spanW + len(matchGap)
	var layout matchLayout
	if len(matches) > 0 {
		layout = layOutAnswerSessions(matches, width-lead, keepTail)
	}

	var b strings.Builder
	for _, row := range rows {
		var line strings.Builder
		answer := padRight(row.Answer, answerW)
		if row.Yes {
			answer = r.plain.Render(answer)
		} else {
			answer = r.dim.Render(answer)
		}
		line.WriteString(answer)
		line.WriteString(matchGap)
		line.WriteString(r.meta.Render(padRight(row.Span, spanW)))
		if row.Session.Session != "" {
			line.WriteString(matchGap)
			line.WriteString(r.answerSessionColumns(row.Session, layout))
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
		b.WriteString("\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// layOutAnswerSessions sizes the session columns into what the answer and span
// columns leave. The count column holds the session's turns alone, there being
// no matched share on these rows.
func layOutAnswerSessions(matches []search.Match, width int, keepTail bool) matchLayout {
	l := matchLayout{keepTail: keepTail}
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		l.count = max(l.count, utf8.RuneCountInString(fmt.Sprintf("%dt", m.Turns)))
		l.label = max(l.label, utf8.RuneCountInString(m.Project))
		l.id = max(l.id, utf8.RuneCountInString(m.Session))
		ids = append(ids, m.Session)
	}
	l.unique = UniqueIDPrefix(ids)
	gaps := 3 * len(matchGap)
	if l.label > 0 {
		gaps += len(matchGap)
	}
	shared := width - len(whenFormat) - l.count - l.id - gaps
	l.label = LabelColumn(l.label, shared)
	l.title = max(shared-l.label, titleFloor)
	return l
}

// answerSessionColumns is the search row's session half: last activity, turns,
// label, title, id.
func (r *renderer) answerSessionColumns(m search.Match, l matchLayout) string {
	var b strings.Builder
	when := strings.Repeat(" ", len(whenFormat))
	if !m.Activity.IsZero() {
		when = m.Activity.Local().Format(whenFormat)
	}
	b.WriteString(r.meta.Render(when))
	b.WriteString(matchGap)
	b.WriteString(r.dim.Render(fmt.Sprintf("%*s", l.count, fmt.Sprintf("%dt", m.Turns))))
	if l.label > 0 {
		b.WriteString(matchGap)
		b.WriteString(r.dim.Render(padRight(fitLabel(m.Project, l.label, l.keepTail), l.label)))
	}
	b.WriteString(matchGap)
	b.WriteString(padRight(r.plain.Render(truncate(OneLine(m.Title), l.title)), l.title))
	b.WriteString(matchGap)
	b.WriteString(SessionID(m.Session, l.unique))
	return b.String()
}
