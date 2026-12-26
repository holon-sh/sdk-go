package file

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Extension = "io.modelcontextprotocol/files"

type File struct {
	Name     string
	MIMEType string
	Size     int64

	open func(context.Context) (io.ReadCloser, error)
}

// Folders and Windows drives, and a name that is itself a folder.
var folder = regexp.MustCompile(`(?s)^(.*[/\\])?([A-Za-z]:)*(\.\.?$)?`)

// New returns a file whose Name has no folder in it, so that it is safe to save under.
func New(name, mimeType string, size int64, open func(context.Context) (io.ReadCloser, error)) File {
	return File{Name: folder.ReplaceAllString(name, ""), MIMEType: cmp.Or(mimeType, "application/octet-stream"), Size: size, open: open}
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
	ID       string  `json:"id"`
	Name     string  `json:"name,omitempty"`
	MIMEType string  `json:"mimeType"`
	Size     int64   `json:"size"`
	Digest   *Digest `json:"digest,omitempty"`
	Data     []byte  `json:"data,omitempty"`
}

type Digest struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

type Settings struct {
	MaxInlineBytes float64 `json:"maxInlineBytes"`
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
	var total float64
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
			switch {
			case f.Size < 0:
				return errors.New("files: the file's size is unknown")
			case float64(f.Size) > server.MaxInlineBytes-total:
				return fmt.Errorf("files: %.0f bytes of files are over the %.0f the server takes in one call", total+float64(f.Size), server.MaxInlineBytes)
			}
			total += float64(f.Size)
			data, err := Read(ctx, f)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			return jsonv2.MarshalEncode(e, Input{
				ID: "file-" + strconv.Itoa(sent), Name: f.Name, MIMEType: f.MIMEType, Size: f.Size,
				Digest: &Digest{"sha-256", base64.RawURLEncoding.EncodeToString(sum[:])}, Data: data,
			})
		})))
	switch {
	case sent == 0:
		return arguments, nil
	case err != nil:
		return nil, err
	}
	return json.RawMessage(raw), nil
}
