package holon

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// markdownType is Markdown's media type with the charset that [RFC 7763 §2] requires, and convertedType the type of a
// converted page, whose tables are GitHub Flavored Markdown's ([RFC 7764 §3.2]).
//
// [RFC 7763 §2]: https://www.rfc-editor.org/rfc/rfc7763.html#section-2
// [RFC 7764 §3.2]: https://www.rfc-editor.org/rfc/rfc7764.html#section-3.2
const (
	markdownType  = "text/markdown; charset=utf-8"
	convertedType = markdownType + "; variant=GFM"
)

// qvalue is at most three decimals between 0 and 1 ([RFC 9110 §12.4.2]).
//
// [RFC 9110 §12.4.2]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.4.2
var qvalue = regexp.MustCompile(`^(0(\.\d{0,3})?|1(\.0{0,3})?)$`)

// prefersMarkdown reports whether a request's [Accept] prefers Markdown to HTML, by the quality of each one's most
// specific range, with a tie going to Markdown only when the field names it.
//
// [Accept]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.1
func prefersMarkdown(accept []string) bool {
	field := strings.Join(accept, ", ")
	type acceptRange struct {
		name string
		q    float64
	}
	var ranges []acceptRange
	for _, part := range strings.Split(field, ",") {
		pieces := strings.Split(part, ";")
		for at, piece := range pieces {
			pieces[at] = strings.ToLower(strings.Trim(piece, " \t"))
		}
		q := "1"
		for _, parameter := range pieces[1:] {
			if value, found := strings.CutPrefix(parameter, "q="); found {
				q = value
				break
			}
		}
		if qvalue.MatchString(q) {
			number, _ := strconv.ParseFloat(q, 64)
			ranges = append(ranges, acceptRange{pieces[0], number})
		}
	}
	quality := func(name string) (float64, bool) {
		major, _, _ := strings.Cut(name, "/")
		for _, candidate := range []string{name, major + "/*", "*/*"} {
			if at := slices.IndexFunc(ranges, func(r acceptRange) bool { return r.name == candidate }); at >= 0 {
				return ranges[at].q, candidate == name
			}
		}
		return 0, false
	}
	markdown, named := quality("text/markdown")
	hypertext, _ := quality("text/html")
	return markdown > 0 && (markdown > hypertext || markdown == hypertext && named)
}

func toMarkdown(page []byte) string {
	document, _ := html.Parse(bytes.NewReader(page))
	var fields []string
	if head := find(document, named("head")); head != nil {
		meta := []struct {
			name  string
			match func(*html.Node) bool
			value func(*html.Node) string
		}{
			{"title", named("title"), func(n *html.Node) string { return collapse(text(n)) }},
			{"description", func(n *html.Node) bool {
				name, _ := attribute(n, "name")
				return n.Data == "meta" && strings.ToLower(name) == "description"
			}, func(n *html.Node) string { content, _ := attribute(n, "content"); return content }},
			{"canonical", func(n *html.Node) bool { return n.Data == "link" && slices.Contains(tokens(n, "rel"), "canonical") },
				func(n *html.Node) string { href, _ := attribute(n, "href"); return href }},
		}
		for _, field := range meta {
			if element := find(head, field.match); element != nil {
				fields = append(fields, field.name+": "+jsonString(field.value(element)))
			}
		}
	}
	root := find(document, func(n *html.Node) bool { return n.Data == "main" && rendered(n) })
	if root == nil {
		root = find(document, named("body"))
	}
	var parts []string
	if len(fields) > 0 {
		parts = append(parts, "---\n"+strings.Join(fields, "\n")+"\n---")
	}
	if root != nil {
		if body := strings.Join(blocks(root), "\n\n"); body != "" {
			parts = append(parts, body)
		}
	}
	return strings.Join(parts, "\n\n") + "\n"
}

func jsonString(value string) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(out.String(), "\n")
}

var (
	skipped    = []string{"head", "script", "style", "template", "noscript", "svg", "math", "canvas", "iframe", "object", "embed", "audio", "video", "input", "select", "textarea"}
	containers = []string{"address", "article", "aside", "body", "details", "div", "dl", "dd", "dt", "fieldset", "figcaption", "figure", "footer", "form", "header", "hgroup", "li", "main", "menu", "nav", "search", "section", "summary"}
	heading    = regexp.MustCompile(`^h([1-6])$`)
	htmlSpace  = regexp.MustCompile(`[ \t\n\f\r]+`)
	markup     = regexp.MustCompile("[\\\\`*_\\[\\]<>#|&~!]")
	backticks  = regexp.MustCompile("`+")
	bullet     = regexp.MustCompile(`^([-+])`)
	ordinal    = regexp.MustCompile(`^(\d+)([.)])`)
)

func block(name string) bool {
	return slices.Contains(containers, name) || slices.Contains([]string{"p", "hr", "pre", "blockquote", "ul", "ol", "table", "tr"}, name) || heading.MatchString(name)
}

func words(n *html.Node) string {
	if n.Type != html.TextNode {
		return ""
	}
	return escape(htmlSpace.ReplaceAllString(n.Data, " "))
}

func children(n *html.Node) []*html.Node {
	if n.Type == html.ElementNode && n.Data == "template" {
		return nil
	}
	return slices.Collect(n.ChildNodes())
}

func attribute(n *html.Node, name string) (string, bool) {
	for _, attr := range n.Attr {
		if attr.Key == name {
			return attr.Val, true
		}
	}
	return "", false
}

func tokens(n *html.Node, name string) []string {
	value, _ := attribute(n, name)
	return slices.DeleteFunc(htmlSpace.Split(strings.ToLower(value), -1), func(token string) bool { return token == "" })
}

func named(name string) func(*html.Node) bool {
	return func(n *html.Node) bool { return n.Data == name }
}

func find(n *html.Node, matches func(*html.Node) bool) *html.Node {
	for _, child := range children(n) {
		if child.Type != html.ElementNode {
			continue
		}
		if matches(child) {
			return child
		}
		if found := find(child, matches); found != nil {
			return found
		}
	}
	return nil
}

// shown reports whether an element is rendered: not one of the skipped kinds, and not [hidden] or [aria-hidden].
//
// [hidden]: https://html.spec.whatwg.org/multipage/interaction.html#the-hidden-attribute
// [aria-hidden]: https://www.w3.org/TR/wai-aria-1.2/#aria-hidden
func shown(n *html.Node) bool {
	_, hidden := attribute(n, "hidden")
	ariaHidden, _ := attribute(n, "aria-hidden")
	return !slices.Contains(skipped, n.Data) && !hidden && ariaHidden != "true"
}

// rendered reports whether an element and every element around it are shown: a page may hold several [main] elements but
// shows one.
//
// [main]: https://html.spec.whatwg.org/multipage/grouping-content.html#the-main-element
func rendered(n *html.Node) bool {
	return shown(n) && (n.Parent == nil || n.Parent.Type != html.ElementNode || rendered(n.Parent))
}

func text(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	if n.Type == html.ElementNode && n.Data == "br" {
		return "\n"
	}
	var out strings.Builder
	for _, child := range children(n) {
		if child.Type != html.ElementNode || shown(child) {
			out.WriteString(text(child))
		}
	}
	return out.String()
}

func blocks(n *html.Node) []string {
	var out []string
	var inline strings.Builder
	flush := func() {
		guarded := lines(inline.String())
		for at, line := range guarded {
			guarded[at] = guard(line)
		}
		if paragraph := strings.Join(guarded, "\\\n"); paragraph != "" {
			out = append(out, paragraph)
		}
		inline.Reset()
	}
	for _, child := range children(n) {
		if child.Type != html.ElementNode {
			inline.WriteString(words(child))
			continue
		}
		if !shown(child) {
			continue
		}
		rendered, isBlock := blockOf(child)
		if !isBlock {
			inline.WriteString(inlineOf(child, false))
			continue
		}
		flush()
		out = append(out, rendered...)
	}
	flush()
	return out
}

func blockOf(n *html.Node) ([]string, bool) {
	name := n.Data
	if level := heading.FindStringSubmatch(name); level != nil {
		content := strings.Join(lines(inlineOf(n, false)), " ")
		if content == "" {
			return nil, true
		}
		depth, _ := strconv.Atoi(level[1])
		return []string{strings.Repeat("#", depth) + " " + content}, true
	}
	switch {
	case name == "p" || slices.Contains(containers, name):
		return blocks(n), true
	case name == "hr":
		return []string{"***"}, true
	case name == "pre":
		if collapse(text(n)) == "" {
			return nil, true
		}
		return []string{fenced(n)}, true
	case name == "blockquote":
		quoted := strings.Join(blocks(n), "\n\n")
		if quoted == "" {
			return nil, true
		}
		quotedLines := strings.Split(quoted, "\n")
		for at, line := range quotedLines {
			quotedLines[at] = ">"
			if line != "" {
				quotedLines[at] = "> " + line
			}
		}
		return []string{strings.Join(quotedLines, "\n")}, true
	case name == "ul" || name == "ol":
		var rendered []string
		for _, item := range children(n) {
			if item.Type != html.ElementNode || item.Data != "li" || !shown(item) {
				continue
			}
			marker := "- "
			if name == "ol" {
				marker = strconv.Itoa(len(rendered)+1) + ". "
			}
			content := strings.Split(strings.Join(blocks(item), "\n\n"), "\n")
			for at, line := range content {
				switch {
				case at == 0:
					content[at] = marker + line
				case line != "":
					content[at] = strings.Repeat(" ", len(marker)) + line
				}
			}
			rendered = append(rendered, strings.Join(content, "\n"))
		}
		if len(rendered) == 0 {
			return nil, true
		}
		return []string{strings.Join(rendered, "\n")}, true
	case name == "table":
		return table(n), true
	}
	return nil, false
}

func inlineOf(n *html.Node, cell bool) string {
	content := func() string {
		var out strings.Builder
		for _, child := range children(n) {
			switch {
			case child.Type != html.ElementNode:
				out.WriteString(words(child))
			case shown(child):
				out.WriteString(inlineOf(child, cell))
			}
		}
		return out.String()
	}
	piped := func(value string) string {
		if cell {
			return strings.ReplaceAll(value, "|", `\|`)
		}
		return value
	}
	switch n.Data {
	case "br":
		return "\n"
	case "img":
		alt, _ := attribute(n, "alt")
		src, hasSource := attribute(n, "src")
		if alt = collapse(alt); alt == "" || !hasSource {
			return ""
		}
		return "![" + escape(alt) + "](" + piped(destination(src)) + ")"
	case "code":
		code := collapse(text(n))
		if code == "" {
			return ""
		}
		return span(piped(code))
	case "a":
		href, hasHref := attribute(n, "href")
		label := strings.Join(lines(content()), " ")
		if label == "" {
			ariaLabel, _ := attribute(n, "aria-label")
			label = escape(collapse(ariaLabel))
		}
		if !hasHref {
			return label
		}
		if label == "" {
			return ""
		}
		return "[" + label + "](" + piped(destination(href)) + ")"
	}
	if block(n.Data) {
		return " " + content() + " "
	}
	return content()
}

func table(n *html.Node) []string {
	var rows []*html.Node
	var collect func(*html.Node)
	collect = func(n *html.Node) {
		for _, child := range children(n) {
			if child.Type != html.ElementNode || !shown(child) {
				continue
			}
			if child.Data == "tr" {
				rows = append(rows, child)
			} else if slices.Contains([]string{"thead", "tbody", "tfoot"}, child.Data) {
				collect(child)
			}
		}
	}
	collect(n)
	cells := make([][]string, len(rows))
	width := 0
	for at, row := range rows {
		for _, cell := range children(row) {
			if cell.Type == html.ElementNode && (cell.Data == "td" || cell.Data == "th") && shown(cell) {
				cells[at] = append(cells[at], strings.Join(lines(inlineOf(cell, true)), " "))
			}
		}
		width = max(width, len(cells[at]))
	}
	if width == 0 {
		return nil
	}
	line := func(row []string) string {
		padded := make([]string, width)
		copy(padded, row)
		return "| " + strings.Join(padded, " | ") + " |"
	}
	out := []string{line(cells[0]), line(slices.Repeat([]string{"---"}, width))}
	for _, row := range cells[1:] {
		out = append(out, line(row))
	}
	return []string{strings.Join(out, "\n")}
}

// fenced is a [fenced code block] with the language the HTML names by a language- class ([HTML §4.5.15]).
//
// [fenced code block]: https://spec.commonmark.org/0.31.2/#fenced-code-blocks
// [HTML §4.5.15]: https://html.spec.whatwg.org/multipage/text-level-semantics.html#the-code-element
func fenced(pre *html.Node) string {
	classes := tokens(pre, "class")
	if code := find(pre, named("code")); code != nil {
		classes = append(classes, tokens(code, "class")...)
	}
	language := ""
	if at := slices.IndexFunc(classes, func(class string) bool { return strings.HasPrefix(class, "language-") }); at >= 0 {
		language = strings.TrimPrefix(classes[at], "language-")
	}
	content := strings.TrimSuffix(text(pre), "\n")
	fence := strings.Repeat("`", max(3, longestRun(content)+1))
	return fence + language + "\n" + content + "\n" + fence
}

// span is a [code span], fenced by more backticks than any run inside it.
//
// [code span]: https://spec.commonmark.org/0.31.2/#code-spans
func span(code string) string {
	fence := strings.Repeat("`", max(1, longestRun(code)+1))
	pad := ""
	if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
		pad = " "
	}
	return fence + pad + code + pad + fence
}

func longestRun(value string) int {
	longest := 0
	for _, run := range backticks.FindAllString(value, -1) {
		longest = max(longest, len(run))
	}
	return longest
}

// destination is a [link destination], between angle brackets when it holds what a bare one cannot.
//
// [link destination]: https://spec.commonmark.org/0.31.2/#link-destination
func destination(href string) string {
	url := strings.NewReplacer("\r", "", "\n", "").Replace(href)
	if url != "" && !strings.ContainsFunc(url, func(r rune) bool { return r <= ' ' || r == 0x7f || strings.ContainsRune("()<>\\", r) }) {
		return url
	}
	return "<" + strings.NewReplacer("<", "\\<", ">", "\\>", "\\", "\\\\").Replace(url) + ">"
}

// collapse [strips and collapses ASCII whitespace].
//
// [strips and collapses ASCII whitespace]: https://infra.spec.whatwg.org/#strip-and-collapse-ascii-whitespace
func collapse(value string) string {
	return strings.Trim(htmlSpace.ReplaceAllString(value, " "), " ")
}

func lines(inline string) []string {
	var out []string
	for line := range strings.SplitSeq(inline, "\n") {
		if line = collapse(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// escape escapes every character CommonMark could read as markup ([CommonMark §2.4]).
//
// [CommonMark §2.4]: https://spec.commonmark.org/0.31.2/#backslash-escapes
func escape(value string) string {
	return markup.ReplaceAllString(value, "\\$0")
}

// guard makes a paragraph read as text where its first characters would start a [list item] or a [thematic break].
//
// [list item]: https://spec.commonmark.org/0.31.2/#list-items
// [thematic break]: https://spec.commonmark.org/0.31.2/#thematic-breaks
func guard(paragraph string) string {
	return ordinal.ReplaceAllString(bullet.ReplaceAllString(paragraph, "\\$1"), "$1\\$2")
}
