package web

import (
	"html"
	"html/template"
	"regexp"
	"strings"
)

// renderMarkdown turns repository Markdown (the Docs tab, issue #105) into
// HTML. The input is untrusted model output, so the renderer only knows a
// small subset (headings, paragraphs, flat lists, block quotes, rules,
// fenced code, pipe tables, inline code, bold, italics and links) and
// escapes every piece of text before wrapping it in tags it chooses itself:
// raw HTML in the input is shown as text, images are not rendered, links
// are kept only for http, https and mailto URLs, and no attribute other than
// href (and fixed rel/hx-boost values) is ever written.
func renderMarkdown(src string) template.HTML {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var b strings.Builder
	var para []string
	flush := func() {
		if len(para) > 0 {
			b.WriteString("<p>" + mdInline(strings.Join(para, " ")) + "</p>\n")
			para = nil
		}
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			flush()
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			flush()
			fence := trimmed[:3]
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), fence); i++ {
				code = append(code, lines[i])
			}
			b.WriteString("<pre><code>" + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>\n")
		case mdHeading.MatchString(trimmed):
			flush()
			m := mdHeading.FindStringSubmatch(trimmed)
			level := min(len(m[1])+1, 6) // the page already has an h1
			tag := "h" + string(rune('0'+level))
			b.WriteString("<" + tag + ">" + mdInline(strings.TrimRight(m[2], "# ")) + "</" + tag + ">\n")
		case mdRule.MatchString(trimmed):
			flush()
			b.WriteString("<hr>\n")
		case strings.HasPrefix(trimmed, ">"):
			flush()
			var quote []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">"); i++ {
				// Nested quotes are flattened (one level only), so the
				// recursive render below never sees another quote.
				quote = append(quote, strings.TrimLeft(lines[i], "> \t"))
			}
			i--
			b.WriteString("<blockquote>" + renderMarkdownString(strings.Join(quote, "\n")) + "</blockquote>\n")
		case mdBullet.MatchString(trimmed), mdNumber.MatchString(trimmed):
			flush()
			re, tag := mdBullet, "ul"
			if mdNumber.MatchString(trimmed) {
				re, tag = mdNumber, "ol"
			}
			var items [][]string
			for ; i < len(lines); i++ {
				t := strings.TrimSpace(lines[i])
				if m := re.FindStringSubmatch(t); m != nil {
					items = append(items, []string{m[1]})
					continue
				}
				// An indented line continues the item; anything else ends the list.
				if t == "" || !strings.HasPrefix(lines[i], " ") {
					break
				}
				items[len(items)-1] = append(items[len(items)-1], t)
			}
			i--
			b.WriteString("<" + tag + ">\n")
			for _, it := range items {
				b.WriteString("<li>" + mdInline(strings.Join(it, " ")) + "</li>\n")
			}
			b.WriteString("</" + tag + ">\n")
		case strings.HasPrefix(trimmed, "|"):
			flush()
			var rows [][]string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|"); i++ {
				rows = append(rows, mdCells(strings.TrimSpace(lines[i])))
			}
			i--
			b.WriteString(mdTable(rows))
		default:
			para = append(para, trimmed)
		}
	}
	flush()
	return template.HTML(b.String())
}

func renderMarkdownString(src string) string { return string(renderMarkdown(src)) }

var (
	mdHeading = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	mdRule    = regexp.MustCompile(`^(\*\s*){3,}$|^(-\s*){3,}$|^(_\s*){3,}$`)
	mdBullet  = regexp.MustCompile(`^[-*+]\s+(.*)$`)
	mdNumber  = regexp.MustCompile(`^\d{1,9}[.)]\s+(.*)$`)
	mdSepCell = regexp.MustCompile(`^:?-{1,}:?$`)

	// Applied to already escaped text, so captured groups are safe to wrap.
	mdImage  = regexp.MustCompile(`!\[([^\]]*)\]\([^()\s]*\)`)
	mdLink   = regexp.MustCompile(`\[([^\]]+)\]\(([^()\s]+)\)`)
	mdBold   = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	mdItalic = regexp.MustCompile(`(^|[\s(])\*([^*\s][^*]*)\*`)
)

// mdCells splits a pipe table row into its cells.
func mdCells(row string) []string {
	row = strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|")
	cells := strings.Split(row, "|")
	for i, c := range cells {
		cells[i] = strings.TrimSpace(c)
	}
	return cells
}

// mdTable renders pipe table rows; a second row of dashes makes the first
// a header.
func mdTable(rows [][]string) string {
	var b strings.Builder
	b.WriteString(`<div class="table-wrap"><table>` + "\n")
	start := 0
	if len(rows) > 1 && isSepRow(rows[1]) {
		b.WriteString("<thead><tr>")
		for _, c := range rows[0] {
			b.WriteString("<th>" + mdInline(c) + "</th>")
		}
		b.WriteString("</tr></thead>\n")
		start = 2
	}
	b.WriteString("<tbody>\n")
	for _, r := range rows[start:] {
		if isSepRow(r) {
			continue
		}
		b.WriteString("<tr>")
		for _, c := range r {
			b.WriteString("<td>" + mdInline(c) + "</td>")
		}
		b.WriteString("</tr>\n")
	}
	b.WriteString("</tbody></table></div>\n")
	return b.String()
}

func isSepRow(cells []string) bool {
	for _, c := range cells {
		if !mdSepCell.MatchString(c) {
			return false
		}
	}
	return len(cells) > 0
}

// mdInline renders inline code, links, bold and italics in one line of
// text, escaping everything.
func mdInline(s string) string {
	var b strings.Builder
	parts := strings.Split(s, "`")
	for i, part := range parts {
		switch {
		case i%2 == 1 && i < len(parts)-1: // between a pair of backticks
			b.WriteString("<code>" + html.EscapeString(part) + "</code>")
		case i%2 == 1: // an unpaired backtick
			b.WriteString("`" + mdText(part))
		default:
			b.WriteString(mdText(part))
		}
	}
	return b.String()
}

// mdText escapes text, then adds links and emphasis to the escaped string.
// Emphasis is applied to link texts and the text between links, never to a
// URL.
func mdText(s string) string {
	e := mdImage.ReplaceAllString(html.EscapeString(s), "$1") // images: alt text only
	var b strings.Builder
	last := 0
	for _, m := range mdLink.FindAllStringSubmatchIndex(e, -1) {
		b.WriteString(mdEmphasis(e[last:m[0]]))
		text, href := mdEmphasis(e[m[2]:m[3]]), e[m[4]:m[5]]
		raw := strings.ToLower(html.UnescapeString(href))
		if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "mailto:") {
			b.WriteString(`<a href="` + href + `" rel="noopener noreferrer nofollow" hx-boost="false">` + text + `</a>`)
		} else {
			b.WriteString(text) // not a safe URL: keep the text only
		}
		last = m[1]
	}
	b.WriteString(mdEmphasis(e[last:]))
	return b.String()
}

// mdEmphasis adds bold and italics to escaped text.
func mdEmphasis(e string) string {
	e = mdBold.ReplaceAllString(e, "<strong>$1</strong>")
	return mdItalic.ReplaceAllString(e, "$1<em>$2</em>")
}
