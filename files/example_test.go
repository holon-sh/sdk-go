package files_test

import (
	"context"
	"log"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/files"
)

type Upload struct {
	Photo files.File `json:"photo" accept:"image/*" maxSize:"5000000"`
}

// anonymous returns the photo without the name its sender gave it.
func anonymous(ctx context.Context, in Upload) (files.File, error) {
	photo, err := in.Photo.Open(ctx)
	if err != nil {
		return files.File{}, err
	}
	return files.Reader("photo", in.Photo.MIMEType, in.Photo.Size, photo), nil
}

// A function takes files in its input, and returns one as its whole result.
func Example() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/shop",
		Version:     "0.1.0",
		Description: "A shop",
	})
	app.Fn.Read("anonymous", "Return a photo without its name.", anonymous)

	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
