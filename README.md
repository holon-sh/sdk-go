# Holon Go SDK

[![CI](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-holonlabs.ai-blue)](https://holonlabs.ai/docs/)
[![Go Reference](https://pkg.go.dev/badge/github.com/holon-sh/sdk-go.svg)](https://pkg.go.dev/github.com/holon-sh/sdk-go)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Apache 2.0 License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/jXExyBdy)

This repository contains the Go runtime for [`holon`](https://github.com/holon-sh/cli).

## Install

```sh
go get github.com/holon-sh/sdk-go@latest
```

## Invoking MCP servers

List the MCP servers your app uses under `sh.holon.requires` in a [`server.json`](https://modelcontextprotocol.io/registry/quickstart#step-4-create-server-json) next to your server. This example uses the public [Hugging Face](https://huggingface.co/docs/hub/en/hf-mcp-server) MCP server:

```json
{
  "name": "com.example/foo",
  "version": "0.1.0",
  "description": "Example Foo",
  "_meta": {
    "io.modelcontextprotocol.registry/publisher-provided": {
      "sh.holon": {
        "requires": {
          "huggingface": { "url": "https://huggingface.co/mcp" }
        }
      }
    }
  }
}
```

### Type-checking MCP invocations

```sh
holon types generate
go test ./...
```

`holon types generate` writes a package with a typed client for each server into your project's `holon` directory. Connect with `holon.Connect` and pass the `*mcp.ClientSession` to the generated client:

```go
import (
	holon "github.com/holon-sh/sdk-go"

	"example.com/foo/holon/huggingface"
)

session, err := holon.Connect(ctx, "huggingface")
if err != nil {
	return err
}
defer session.Close()

hub := huggingface.Client{Caller: session}

query, limit := "llama", "3"

hub.HubRepoSearch(ctx, huggingface.HubRepoSearchInput{Query: &query})

hub.HubRepoSearch(ctx, huggingface.HubRepoSearchInput{Limit: &limit})
// cannot use &limit (value of type *string) as *"encoding/json".Number value in struct literal

hub.HubSearch(ctx, huggingface.HubRepoSearchInput{Query: &query})
// hub.HubSearch undefined (type huggingface.Client has no field or method HubSearch)
```

Sessions can be shared across requests. Calls carry the requester's identity from `ctx` (valid for up to 5 minutes per request), or override it per call with `holon.ActAs(ctx, subject)` or `holon.AsApp(ctx)`, also to wait longer than that for a task. Pass `holon.WithActor(app)` only when calling on behalf of another app whose `mayAct` lists this app. MCP resource subscriptions (`session.Subscribe`) are not supported on shared sessions.

## Tasks, watching and events

Two options say more about a function. Here an app `reports` has one function of each kind; `addExport`, `findExport` and `stopExport` are its own table of exports, which its worker reads, and `ordersAfter`, `newestOrderID` and `countOpen` its own database code:

```go
type InStore struct {
	Store string `json:"store"`
}

type Export struct {
	URL string `json:"url"`
}

// exportOrders adds a row for the worker, and returns its random ID. WithTask below makes the row an MCP task.
func exportOrders(ctx holon.WriteContext, in InStore) (string, error) {
	return addExport(ctx, in.Store, holon.Context(ctx).Principal)
}

// exportState says how an export is. Callers of exportOrders get the Value.
func exportState(ctx context.Context, id string) (*holon.TaskState[Export], error) {
	row, err := findExport(ctx, id, holon.Context(ctx).Principal)
	if err != nil || row == nil {
		return nil, err // nil: this caller has no such export
	}
	// The worker sets Status to holon.TaskWorking, TaskCompleted or TaskFailed.
	return &holon.TaskState[Export]{Status: row.Status, Message: row.Problem, Value: Export{URL: row.URL}}, nil
}

func cancelExport(ctx holon.WriteContext, id string) error {
	return stopExport(ctx, id, holon.Context(ctx).Principal)
}

type OrdersSince struct {
	Store string       `json:"store"`
	Since holon.Cursor `json:"since,omitempty"` // Holon fills this in for a subscriber
}

// orderPlaced returns the orders with an ID above in.Since. WithNow below makes each of them an event.
func orderPlaced(ctx context.Context, in OrdersSince) ([]Order, error) {
	return ordersAfter(ctx, in.Store, in.Since)
}

// newestOrder is where a new subscriber starts.
func newestOrder(ctx context.Context, in OrdersSince) (holon.Cursor, error) {
	return newestOrderID(ctx, in.Store)
}

type Count struct {
	Orders int `json:"orders"`
}

// openOrders declares nothing more, because every read without WithTask can be watched.
func openOrders(ctx context.Context, in InStore) (Count, error) {
	n, err := countOpen(ctx, in.Store)
	return Count{Orders: n}, err
}

func main() {
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/reports", Version: "0.1.0", Description: "Order reports"})
	app.Fn.Write("Export a store's orders to a file.", exportOrders, holon.WithNonDestructive(), holon.WithTask(exportState, cancelExport))
	app.Fn.Read("Orders placed in a store, oldest first.", orderPlaced, holon.WithNow(newestOrder))
	app.Fn.Read("How many orders a store has open.", openOrders)
	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

The task is the app's own: neither Holon nor this package keeps, retries or ends it. So the app decides who may ask about it, what a deploy does to the work, and when to forget it. MCP requires an ID that nobody can guess. The request is over while the work goes on, so the work calls other apps with `holon.ActAs` or `holon.AsApp`.

After a change that no write function made, such as in a webhook, call `app.Changed(ctx)`, so that watchers and subscribers read again.

An app `shop` lists `reports` under `requires`, and `holon types generate` writes the package `reports` with `Client`, `Tasks`, `Watches` and `Events`. They take the session that `shop` opens when it starts:

```go
var session *mcp.ClientSession // session, err = holon.Connect(ctx, "reports") in main
```

### Starting a task

A plain call, `reports.Client{Caller: session}.ExportOrders(ctx, in)`, starts the task and asks until it has ended. To come back later, in another request or process, start it and keep the ID:

```go
type InStore struct {
	Store string `json:"store"`
}

type ExportID struct {
	ID string `json:"id"`
}

// startExport starts the function and answers at once with the ID to collect the file with.
func startExport(ctx holon.WriteContext, in InStore) (ExportID, error) {
	run, err := reports.Tasks{Caller: session}.ExportOrders().Start(ctx, reports.ExportOrdersInput{Store: in.Store})
	if err != nil {
		return ExportID{}, err
	}
	return ExportID{ID: run.ID()}, nil
}

type ExportState struct {
	Done bool   `json:"done"`
	URL  string `json:"url,omitempty"`
}

// getExport takes the ID that startExport returned.
func getExport(ctx context.Context, in ExportID) (ExportState, error) {
	run := reports.Tasks{Caller: session}.ExportOrders().Get(in.ID)
	file, done, err := run.Poll(ctx) // asks once. run.Result(ctx) waits for the end instead
	if errors.Is(err, holon.ErrTaskCancelled) {
		return ExportState{}, &holon.ToolError{Message: "The export was stopped."}
	}
	return ExportState{Done: done, URL: file.Url}, err
}
```

`Cancel` on the same task runs `cancelExport`. A failed export is the same error as a refused call. An MCP client that does not support tasks can't call `exportOrders`.

### Subscribing to events

Events need Holon in front of the app. It keeps no place for a subscriber, so `shop` saves its own. `loadCursor`, `saveCursor` and `reserveStock` are its own database code:

```go
// reserveNewOrders handles every order once it is placed, and goes on where it was after a restart.
func reserveNewOrders(ctx context.Context) error {
	cursor, err := loadCursor(ctx) // from shop's own database. nil the first time, which starts at the next order
	if err != nil {
		return err
	}
	placed, err := reports.Events{Caller: session}.OrderPlaced(ctx, reports.OrderPlacedInput{Store: "sf", Since: cursor})
	if err != nil {
		return err
	}
	if err := saveCursor(ctx, string(placed.Cursor())); err != nil {
		return err
	}
	for event, err := range placed.All() { // connects again by itself
		if err != nil {
			return err
		}
		if err := reserveStock(ctx, event.Data.Id); err != nil { // safe to repeat: an order can come again
			return err
		}
		if err := saveCursor(ctx, string(placed.Cursor())); err != nil { // now the place right after this order
			return err
		}
	}
	return ctx.Err()
}
```

### Watching a read

```go
var open atomic.Int64 // the number of open orders, for shop to show

// countOpenOrders keeps open current: each pass is a new answer of openOrders, after something in reports changed.
func countOpenOrders(ctx context.Context) error {
	for count, err := range (reports.Watches{Caller: session}).OpenOrders(ctx, reports.OpenOrdersInput{Store: "sf"}) {
		if err != nil {
			return err
		}
		open.Store(count.Orders)
	}
	return ctx.Err()
}
```

`shop` runs both in the background from when it starts, as itself and for no person: `go func() { log.Print(reserveNewOrders(holon.AsApp(ctx))) }()`. Don't exit there: `holon types generate` starts `shop` without its environment, where each call to `reports` returns `holon.ErrNotBound`.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).
