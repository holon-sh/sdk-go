package holon

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"golang.org/x/net/html"
)

// markdownType is Markdown's media type with the charset that [RFC 7763 §2] requires.
//
// [RFC 7763 §2]: https://www.rfc-editor.org/rfc/rfc7763.html#section-2
const markdownType = "text/markdown; charset=utf-8"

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

// toMarkdown is a page's Markdown: its [main] element, or else its body, without the elements a reader is not shown.
//
// [main]: https://html.spec.whatwg.org/multipage/grouping-content.html#the-main-element
func toMarkdown(page []byte) string {
	document, _ := html.Parse(bytes.NewReader(page))
	var unshown []*html.Node
	for n := range document.Descendants() {
		if n.Type == html.ElementNode && (slices.Contains([]string{"script", "style", "template", "noscript"}, n.Data) ||
			slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "hidden" || a.Key == "aria-hidden" && a.Val == "true" })) {
			unshown = append(unshown, n)
		}
	}
	for _, n := range unshown {
		n.Parent.RemoveChild(n)
	}
	root := document
	for n := range document.Descendants() {
		if n.Type == html.ElementNode && n.Data == "main" {
			root = n
			break
		}
	}
	markdown, _ := htmltomarkdown.ConvertNode(root)
	return strings.TrimSpace(string(markdown)) + "\n"
}
