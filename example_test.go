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
func cancelOrder(ctx holon.WriteContext, in OrderID) (holon.NoOutput, error) {
	_, err := db.ExecContext(ctx, "DELETE FROM orders WHERE id = $1", in.ID)
	return holon.NoOutput{}, err
}

// An app declares each function by what it can do, and [App.Serve] serves them all.
func Example() {
	app := holon.MustNewApp(holon.AppConfig{
		Name:        "com.example/orders",
		Version:     "0.1.0",
		Description: "Find and cancel orders",
	})
	find := app.Fn.Read("Find an order.", findOrder)
	cancel := app.Fn.WriteConfirmed("Cancel an order.", cancelOrder, confirmCancel)

	fmt.Println(find.Name(), cancel.Name())
	// Output: findOrder cancelOrder
}

type OrdersAfter struct {
	Since holon.Cursor `json:"since,omitempty"`
}

// ordersPlaced compares places, so an order that is deleted later leaves no gap.
func ordersPlaced(ctx context.Context, in OrdersAfter) ([]Order, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, item FROM orders WHERE id > $1 ORDER BY id LIMIT 100", in.Since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orders []Order
	for rows.Next() {
		var order Order
		if err := rows.Scan(&order.ID, &order.Item); err != nil {
			return nil, err
		}
		orders = append(orders, order)
	}
	return orders, rows.Err()
}

func newestOrder(ctx context.Context, _ OrdersAfter) (newest holon.Cursor, err error) {
	return newest, db.QueryRowContext(ctx, "SELECT coalesce(max(id), '') FROM orders").Scan(&newest)
}

// An event source is a read that takes a place and returns the rows after it.
func ExampleWithNow() {
	app := holon.MustNewApp(holon.AppConfig{
		Name:        "com.example/orders",
		Version:     "0.1.0",
		Description: "Find and cancel orders",
	})
	placed := app.Fn.Read("Orders placed, oldest first.", ordersPlaced, holon.WithNow(newestOrder))

	fmt.Println(placed.Name())
	// Output: ordersPlaced
}
