// Package files types the files a function takes and the file it returns. A field that takes files states the most bytes
// each can hold in a maxSize tag and, if it is a slice, the most files in a maxItems tag. An accept tag limits the types.
package files

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"

	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// File has the Name, MIMEType and Size in bytes its sender gave. A received file's Name has no folder in it.
// Open(ctx) returns its bytes for the caller to close.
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
	return file.New(filepath.Base(name), mime.TypeByExtension(filepath.Ext(name)), info.Size(), func(context.Context) (io.ReadCloser, error) {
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

// Downloads returns the files in a tool's result.
func Downloads(result *mcp.CallToolResult) []File {
	var files []File
	for _, content := range result.Content {
		embedded, ok := content.(*mcp.EmbeddedResource)
		if !ok || embedded.Resource == nil || embedded.Resource.Blob == nil {
			continue
		}
		blob, name := embedded.Resource.Blob, ""
		if uri, err := url.Parse(embedded.Resource.URI); err == nil {
			name = file.Base(uri.Path)
		}
		files = append(files, file.New(name, embedded.Resource.MIMEType, int64(len(blob)), func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(blob)), nil
		}))
	}
	return files
}
