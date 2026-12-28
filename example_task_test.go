package holon_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"

	holon "github.com/holon-sh/sdk-go"
)

// exports is opened before the app serves. A worker makes the CSV of each row that has none.
var exports *sql.DB

type Export struct {
	CSV string `json:"csv"`
}

func startExport(ctx context.Context, _ struct{}) (string, error) {
	owner, err := holon.Owner(ctx)
	if err != nil {
		return "", err
	}
	id := rand.Text()
	_, err = exports.ExecContext(ctx, "INSERT INTO exports (id, owner) VALUES ($1, $2)", id, owner)
	return id, err
}

func exportStatus(ctx context.Context, id string) (*holon.TaskState[Export], error) {
	owner, err := holon.Owner(ctx)
	if err != nil {
		return nil, err
	}
	var done int
	var csv sql.NullString
	err = exports.QueryRowContext(ctx,
		"SELECT done, csv FROM exports WHERE id = $1 AND owner = $2", id, owner).Scan(&done, &csv)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !csv.Valid {
		return &holon.TaskState[Export]{Status: holon.TaskWorking, Message: fmt.Sprintf("%d orders", done)}, nil
	}
	return &holon.TaskState[Export]{Status: holon.TaskCompleted, Value: Export{CSV: csv.String}}, nil
}

// stopExport runs only for a task that exportStatus says the caller has.
func stopExport(ctx context.Context, id string) error {
	_, err := exports.ExecContext(ctx, "DELETE FROM exports WHERE id = $1", id)
	return err
}

// The app keeps the work in its own database, so it survives a deploy.
func ExampleTasks_Write() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/shop",
		Version:     "0.1.0",
		Description: "A shop",
	})
	app.Task.Write("export_orders", "Export the caller's orders as CSV.", startExport, exportStatus).
		Cancel(stopExport).
		NonDestructive()

	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
