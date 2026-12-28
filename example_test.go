package holon_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	holon "github.com/holon-sh/sdk-go"
)

// db is opened before the app serves.
var db *sql.DB

type OrderID struct {
	ID string `json:"id"`
}

type Order struct {
	ID   string `json:"id"`
	Item string `json:"item"`
}

func findOrder(ctx context.Context, in OrderID) (Order, error) {
	order := Order{ID: in.ID}
	err := db.QueryRowContext(ctx, "SELECT item FROM orders WHERE id = $1", in.ID).Scan(&order.Item)
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, &holon.ToolError{Message: "There is no order " + in.ID + "."}
	}
	return order, err
}

// confirmCancel names the order in the question the caller has to accept.
func confirmCancel(ctx context.Context, in OrderID) (holon.Question, error) {
	order, err := findOrder(ctx, in)
	if err != nil {
		return holon.Question{}, err
	}
	return holon.Ask(fmt.Sprintf("Cancel order %s for %s?", order.ID, order.Item)), nil
}

// cancelOrder runs once the caller accepts.
func cancelOrder(ctx context.Context, in OrderID) error {
	_, err := db.ExecContext(ctx, "DELETE FROM orders WHERE id = $1", in.ID)
	return err
}

// An app declares each function by what it can do, and [App.Serve] serves them all.
func Example() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/orders",
		Version:     "0.1.0",
		Description: "Find and cancel orders",
	})
	find := app.Fn.Read("find_order", "Find an order.", findOrder)
	cancel := app.Fn.Write("cancel_order", "Cancel an order.", holon.Void(cancelOrder)).
		Confirm(confirmCancel)

	fmt.Println(find.Name(), cancel.Name())
	// Output: find_order cancel_order
}
