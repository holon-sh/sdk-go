package holon_test

import (
	"context"
	"database/sql"
	"log"

	holon "github.com/holon-sh/sdk-go"
)

// sales is opened before the app serves.
var sales *sql.DB

type Store struct {
	Store string `json:"store"`
}

type Sale struct {
	ID   int64  `json:"id"`
	Item string `json:"item"`
}

// salesAfter returns the sales that a subscriber who has seen since has not seen yet, oldest first.
func salesAfter(ctx context.Context, in Store, since string) ([]Sale, error) {
	rows, err := sales.QueryContext(ctx,
		"SELECT id, item FROM sales WHERE store = $1 AND id > coalesce(nullif($2, '')::bigint, 0) ORDER BY id LIMIT 100",
		in.Store, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []Sale
	for rows.Next() {
		var sale Sale
		if err := rows.Scan(&sale.ID, &sale.Item); err != nil {
			return nil, err
		}
		found = append(found, sale)
	}
	return found, rows.Err()
}

// newestSale returns the ID that a new subscriber starts after.
func newestSale(ctx context.Context, in Store) (newest string, err error) {
	return newest, sales.QueryRowContext(ctx,
		"SELECT coalesce(max(id)::text, '') FROM sales WHERE store = $1", in.Store).Scan(&newest)
}

// A subscriber gets each row of a table once. The rows need an id that only grows.
func ExampleApp_Event() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/shop",
		Version:     "0.1.0",
		Description: "A shop",
	})
	app.Event("order_placed", "An order was placed in a store.", salesAfter, newestSale)

	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
