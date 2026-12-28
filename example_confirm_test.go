package holon_test

import (
	"context"
	"fmt"
	"log"
	"sync"

	holon "github.com/holon-sh/sdk-go"
)

var prices sync.Map

type Item struct {
	Item string `json:"item"`
}

func confirmRemove(_ context.Context, in Item) (holon.Question, error) {
	if _, ok := prices.Load(in.Item); !ok {
		return holon.Question{}, &holon.ToolError{Message: in.Item + " is not on sale."}
	}
	return holon.Ask(fmt.Sprintf("Stop selling %s?", in.Item)).Typed(in.Item), nil
}

func remove(_ context.Context, in Item) error {
	prices.Delete(in.Item)
	return nil
}

// The function runs once the caller has typed the item's name.
func ExampleWriteFn_Confirm() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/shop",
		Version:     "0.1.0",
		Description: "A shop",
	})
	app.Fn.Write("remove", "Stop selling an item.", holon.Void(remove)).Confirm(confirmRemove)

	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
