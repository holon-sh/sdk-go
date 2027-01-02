// Package files types the files a function takes and the file it returns. A field that takes files states the most bytes
// each can hold in a maxSize tag and, if it is a slice, the most files in a maxItems tag. An accept tag limits the types.
package files

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// File has the Name, MIMEType and Size in bytes its sender gave, the Name without any folder, and Open(ctx) returns its
// bytes for the caller to close.
type File = file.File

// Path returns the file at a path, with the base name and the media type of its extension.
func Path(name string) (File, error) {
	info, err := os.Stat(name)
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() {
		return File{}, errors.New("files: " + name + " is not a regular file")
	}
	// Without the charset it adds to text, which nothing here has checked.
	mimeType, _, _ := strings.Cut(mime.TypeByExtension(filepath.Ext(name)), ";")
	return file.New(name, mimeType, info.Size(), func(context.Context) (io.ReadCloser, error) {
		return os.Open(name)
	}), nil
}

// Reader returns a file of size bytes that can be read once, from r, which is closed with it if it is an [io.Closer].
func Reader(name, mimeType string, size int64, r io.Reader) File {
	return file.New(name, mimeType, size, func(context.Context) (io.ReadCloser, error) {
		if body, ok := r.(io.ReadCloser); ok {
			return body, nil
		}
		return io.NopCloser(r), nil
	})
}

// Downloads returns the files in a tool's result: its embedded resources, images, and audio.
func Downloads(result *mcp.CallToolResult) []File {
	var files []File
	for _, content := range result.Content {
		var name, mimeType string
		var data []byte
		switch part := content.(type) {
		case *mcp.EmbeddedResource:
			if part == nil || part.Resource == nil {
				continue
			}
			held := part.Resource
			data, mimeType = held.Blob, held.MIMEType
			if data == nil {
				data, mimeType = []byte(held.Text), cmp.Or(mimeType, "text/plain")
			}
			name, _ = url.PathUnescape(held.URI[:strings.IndexAny(held.URI+"?", "?#")])
		case *mcp.ImageContent:
			if part == nil {
				continue
			}
			name, _ = part.Meta[file.NameMeta].(string)
			data, mimeType = part.Data, part.MIMEType
		case *mcp.AudioContent:
			if part == nil {
				continue
			}
			name, _ = part.Meta[file.NameMeta].(string)
			data, mimeType = part.Data, part.MIMEType
		default:
			continue
		}
		files = append(files, file.New(name, mimeType, int64(len(data)), func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}))
	}
	return files
}
