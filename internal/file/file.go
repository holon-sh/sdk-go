package file

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Extension = "io.modelcontextprotocol/files"

type File struct {
	Name     string
	MIMEType string
	Size     int64

	open func(context.Context) (io.ReadCloser, error)
}

func New(name, mimeType string, size int64, open func(context.Context) (io.ReadCloser, error)) File {
	return File{Name: name, MIMEType: cmp.Or(mimeType, "application/octet-stream"), Size: size, open: open}
}

// Base returns the last element of a name, split at both separators so that it is safe to save under on any system.
func Base(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	if name == "." || name == ".." {
		return ""
	}
	return name
}

func (f File) Open(ctx context.Context) (io.ReadCloser, error) {
	switch {
	case f.open == nil:
		return nil, errors.New("files: the file has no content")
	case f.Size < 0:
		return nil, errors.New("files: the file's size is unknown")
	}
	return f.open(ctx)
}

func Read(ctx context.Context, f File) ([]byte, error) {
	body, err := f.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, f.Size+1))
	if err == nil && int64(len(data)) != f.Size {
		err = fmt.Errorf("files: the content is not the %d bytes its size says", f.Size)
	}
	return data, err
}

type Input struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	MIMEType string `json:"mimeType"`
	Size     int64  `json:"size"`
	Data     []byte `json:"data,omitempty"`
}

type Settings struct {
	MaxInlineBytes int64   `json:"maxInlineBytes"`
	Revision       *string `json:"revision"`
}

func Declared(extensions map[string]any) (Settings, bool) {
	var settings *Settings
	raw, err := json.Marshal(extensions[Extension])
	if err != nil || json.Unmarshal(raw, &settings) != nil || settings == nil || settings.Revision != nil {
		return Settings{}, false
	}
	return *settings, true
}

func Inline(ctx context.Context, arguments any, discover func() (*mcp.ServerCapabilities, error)) (any, error) {
	var server Settings
	var total int64
	sent := 0
	raw, err := jsonv2.Marshal(arguments, json.DefaultOptionsV1(), jsonv2.WithMarshalers(
		jsonv2.MarshalToFunc(func(e *jsontext.Encoder, f File) error {
			if sent++; sent == 1 {
				capabilities, err := discover()
				if err != nil {
					return err
				}
				declared := false
				if capabilities != nil {
					server, declared = Declared(capabilities.Extensions)
				}
				if !declared {
					return errors.New("files: the server does not take files")
				}
			}
			if total += f.Size; total > server.MaxInlineBytes {
				return fmt.Errorf("files: %d bytes of files are over the %d the server takes in one call", total, server.MaxInlineBytes)
			}
			data, err := Read(ctx, f)
			if err != nil {
				return err
			}
			return jsonv2.MarshalEncode(e, Input{ID: "file-" + strconv.Itoa(sent), Name: f.Name, MIMEType: f.MIMEType, Size: f.Size, Data: data})
		})))
	switch {
	case sent == 0:
		return arguments, nil
	case err != nil:
		return nil, err
	}
	return json.RawMessage(raw), nil
}
