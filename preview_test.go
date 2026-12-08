package holon_test

import (
	"encoding/binary"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestPagePreview(t *testing.T) {
	png := string(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 1200), 630))
	tags := func(pairs [][2]string) string {
		var tags strings.Builder
		for _, pair := range pairs {
			key := "name"
			if strings.HasPrefix(pair[0], "og:") {
				key = "property"
			}
			tags.WriteString("<meta " + key + `="` + pair[0] + `" content="` + pair[1] + `">`)
		}
		return tags.String()
	}
	about := `<title>Board</title><meta name="description" content="Draw &amp; &quot;share&quot;">`
	text := [][2]string{{"og:type", "website"}, {"og:title", "Board"}, {"og:description", "Draw &#38; &#34;share&#34;"}, {"og:url", "https://board.example/board/docs/"}}
	image := [][2]string{{"og:image", "https://board.example/board/og.png"}, {"og:image:width", "1200"}, {"og:image:height", "630"}}
	for _, c := range []struct {
		name   string
		files  map[string]string
		page   func(head string) string
		added  [][2]string
		player int
	}{
		{
			name:  "image and video",
			files: map[string]string{"og.png": png, "og.mp4": "video"},
			page: func(head string) string {
				return `<?xml version=1.0?><!doctype html><!-- <head> --><html lang="en"><head>` + head + about + `<script>const end = "</head>";</script></head><body></body></html>`
			},
			added: slices.Concat(text, image, [][2]string{
				{"og:video", "https://board.example/board/og.mp4"}, {"og:video:type", "video/mp4"},
				{"twitter:card", "player"},
				{"twitter:player", "https://board.example/board/og-player.html"}, {"twitter:player:width", "1200"}, {"twitter:player:height", "630"},
				{"twitter:player:stream", "https://board.example/board/og.mp4"}, {"twitter:player:stream:content_type", "video/mp4"},
			}),
			player: http.StatusOK,
		},
		{
			name:   "image only, in a head without tags of its own",
			files:  map[string]string{"og.png": png},
			page:   func(head string) string { return "<!doctype html><html>" + head + about + "<p>Draw</p></html>" },
			added:  slices.Concat(text, image, [][2]string{{"twitter:card", "summary_large_image"}}),
			player: http.StatusNotFound,
		},
		{
			name:  "the page's own title, and its own image instead of any media",
			files: map[string]string{"og.png": png, "og.mp4": "video"},
			page: func(head string) string {
				return "<head>" + head + about + tags([][2]string{{"og:title", "Mine"}, {"og:image", "https://cdn.example/mine.png"}}) + "</head>"
			},
			added:  [][2]string{{"og:type", "website"}, text[2], text[3], {"twitter:card", "summary_large_image"}},
			player: http.StatusOK,
		},
		{
			name:   "no image",
			files:  map[string]string{"og.mp4": "video"},
			page:   func(head string) string { return "<head>" + head + about + "</head>" },
			player: http.StatusNotFound,
		},
	} {
		files := map[string]string{"docs/index.html": c.page("")}
		maps.Copy(files, c.files)
		origin := servePage(t, files)
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/docs/", nil)
		request.Header.Set("X-Forwarded-Proto", "https, http")
		request.Header.Set("X-Forwarded-Host", "board.example, gateway.internal")
		request.Header.Set("X-Forwarded-Prefix", "/board/")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if want := c.page(tags(c.added)); string(body) != want {
			t.Errorf("%s: got %q, want %q", c.name, body, want)
		}
		request, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/og-player.html", nil)
		response, err = http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != c.player {
			t.Errorf("%s: player %d", c.name, response.StatusCode)
		}
	}
}
