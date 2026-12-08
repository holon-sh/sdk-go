package holon

import (
	"cmp"
	"encoding/binary"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

type media struct {
	width, height uint32
	video         bool
}

// previewed is og.png's size, from its [IHDR] chunk, and whether og.mp4 is beside it.
//
// [IHDR]: https://www.w3.org/TR/png-3/#11IHDR
func previewed(directory string) (media, bool) {
	png, found := page(directory, "/og.png")
	if !found {
		return media{}, false
	}
	defer png.file.Close()
	video, filmed := page(directory, "/og.mp4")
	if filmed {
		video.file.Close()
	}
	var header [24]byte
	_, _ = io.ReadFull(png.file, header[:])
	return media{binary.BigEndian.Uint32(header[16:]), binary.BigEndian.Uint32(header[20:]), filmed}, true
}

var (
	headEnd = regexp.MustCompile(`(?i)</head\s*>`)
	escaper = strings.NewReplacer("&", "&#38;", `"`, "&#34;", "<", "&#60;")
)

// withPreview is a page with the [Open Graph] and [X card] tags it lacks for its og.png and og.mp4, before its
// `</head>`. A tag the page has keeps its [structured properties] too, and a page that names its own image or video gets
// none of these.
//
// [Open Graph]: https://ogp.me/
// [X card]: https://developer.x.com/en/docs/x-for-websites/cards/overview/markup
// [structured properties]: https://ogp.me/#structured
func withPreview(page string, r *http.Request, m media) string {
	end := headEnd.FindStringIndex(page)
	if end == nil {
		return page
	}
	document, _ := html.Parse(strings.NewReader(page))
	has := map[string]bool{}
	title, titled, description, described := "", false, "", false
	for n := range document.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		switch {
		case n.Data == "meta":
			property, found := attribute(n, "property")
			name, _ := attribute(n, "name")
			if !found {
				property = name
			}
			has[strings.ToLower(property)] = true
			if name == "description" && !described {
				description, _ = attribute(n, "content")
				described = true
			}
		case n.Data == "title" && !titled:
			var text strings.Builder
			for child := range n.Descendants() {
				if child.Type == html.TextNode {
					text.WriteString(child.Data)
				}
			}
			title = strings.Join(strings.FieldsFunc(text.String(), func(char rune) bool { return strings.ContainsRune(" \t\n\r\f", char) }), " ")
			titled = true
		}
	}
	origin := cmp.Or(r.Header.Get("X-Forwarded-Proto"), "http") + "://" + cmp.Or(r.Header.Get("X-Forwarded-Host"), r.Host)
	width, height := strconv.FormatUint(uint64(m.width), 10), strconv.FormatUint(uint64(m.height), 10)
	own := has["og:image"] || has["og:video"] || has["twitter:image"] || has["twitter:player"]
	playing := m.video && !own
	card := "summary_large_image"
	if playing {
		card = "player"
	}
	groups := [][][2]string{
		{{"og:type", "website"}},
		{{"og:title", title}},
		{{"og:description", description}},
		{{"og:url", origin + r.URL.EscapedPath()}},
	}
	if !own {
		groups = append(groups, [][2]string{{"og:image", origin + "/og.png"}, {"og:image:type", "image/png"}, {"og:image:width", width}, {"og:image:height", height}})
	}
	if playing {
		groups = append(groups, [][2]string{{"og:video", origin + "/og.mp4"}, {"og:video:type", "video/mp4"}, {"og:video:width", width}, {"og:video:height", height}})
	}
	groups = append(groups, [][2]string{{"twitter:card", card}})
	if !own {
		groups = append(groups, [][2]string{{"twitter:image", origin + "/og.png"}})
	}
	if playing {
		groups = append(groups, [][2]string{
			{"twitter:player", origin + "/og-player.html"}, {"twitter:player:width", width}, {"twitter:player:height", height},
			{"twitter:player:stream", origin + "/og.mp4"}, {"twitter:player:stream:content_type", "video/mp4"},
		})
	}
	var tags strings.Builder
	for _, group := range groups {
		if group[0][1] == "" || has[group[0][0]] {
			continue
		}
		for _, tag := range group {
			key := "name"
			if strings.HasPrefix(tag[0], "og:") {
				key = "property"
			}
			tags.WriteString("<meta " + key + `="` + tag[0] + `" content="` + escaper.Replace(tag[1]) + `">`)
		}
	}
	return page[:end[0]] + tags.String() + page[end[0]:]
}

func attribute(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

// player is the page an [X player card] embeds: og.mp4, muted and looping, over og.png.
//
// [X player card]: https://developer.x.com/en/docs/x-for-websites/cards/overview/player-card
const player = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex"><title>Player</title><style>html,body{height:100%;margin:0;overflow:hidden;background:#000}video{display:block;width:100%;height:100%;object-fit:cover}</style></head><body><video src="og.mp4" poster="og.png" autoplay muted loop playsinline></video></body></html>
`
