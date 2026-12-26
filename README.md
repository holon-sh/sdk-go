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

Sessions can be shared across requests. Calls carry the requester's identity from `ctx` (valid for up to 5 minutes per request), or override it per call with `holon.ActAs(ctx, subject)` or `holon.AsApp(ctx)`. Pass `holon.WithActor(app)` only when calling on behalf of another app whose `mayAct` lists this app. MCP resource subscriptions (`session.Subscribe`) are not supported on shared sessions.

A call that fails returns the `*Error` of that server's package, whose `Result` is the server's whole answer:

```go
if failed, ok := errors.AsType[*huggingface.Error](err); ok {
	log.Print(huggingface.Text(failed.Result))
}
```

It is not a `*holon.ToolError`, which is what a function of your own returns to refuse a call, so returning `err` as it is does not show your caller what the other server said.

### From a script

Holon tells an app where the servers it requires are. A program that you run yourself reads the address of each from an environment variable, `<NAME>_MCP_URL`:

```sh
REPORTS_MCP_URL=https://holon.example.com/mcp/reports go run ./cmd/export
```

## Functions

An app's functions are MCP tools, described by their types and a sentence each. `openOrders` and `cancel` are the app's own database code:

```go
type Order struct {
	ID   string `json:"id"`
	Item string `json:"item"`
}

type OrderID struct {
	ID string `json:"id"`
}

func listOrders(ctx context.Context, _ holon.NoInput) ([]Order, error) {
	return openOrders(ctx)
}

func confirmCancel(_ context.Context, in OrderID) (holon.Question, error) {
	return holon.Ask("Cancel order " + in.ID + "?"), nil
}

// cancelOrder runs once the caller accepts.
func cancelOrder(ctx holon.WriteContext, in OrderID) (holon.NoOutput, error) {
	return holon.NoOutput{}, cancel(ctx, in.ID)
}

func main() {
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/shop", Version: "0.1.0", Description: "A shop's orders"})
	app.Fn.Read("List the open orders.", listOrders)
	app.Fn.WriteConfirmed("Cancel an order.", cancelOrder, confirmCancel)
	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

A function returns any value that has a JSON schema, a `files.File` or `holon.NoOutput`. Over MCP a value that is not an object is the member `result`, so a generated client returns `ListOrdersOutput{Result: ...}`.

The question gets the function's input, and the zero `Question` asks nothing. `holon.Ask("Cancel every order?").Typed("cancel")` is accepted by typing that text. Another app answers the question with `holon.Connect(ctx, "shop", holon.WithElicitation(...))`, and gets a `*shop.Error` when it does not.

## Tasks, watching and events

A function is an ordinary function that returns its value. Two options say more about it. Here an app `reports` has one function of each kind; `allOrders`, `upload`, `ordersAfter`, `newestOrderID` and `countOpen` are its own database and storage code:

```go
type InStore struct {
	Store string `json:"store"`
}

type Export struct {
	URL string `json:"url"`
}

// exportOrders is an ordinary function. WithTask below lets a caller start it and collect the result later.
func exportOrders(ctx holon.WriteContext, in InStore) (Export, error) {
	orders, err := allOrders(ctx, in.Store) // stops when ctx ends, which a cancel does
	if err != nil {
		return Export{}, err
	}
	url, err := upload(ctx, orders)
	return Export{URL: url}, err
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

// openOrders declares nothing more, because every read can be watched.
func openOrders(ctx context.Context, in InStore) (Count, error) {
	n, err := countOpen(ctx, in.Store)
	return Count{Orders: n}, err
}

func main() {
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/reports", Version: "0.1.0", Description: "Order reports"})
	app.Fn.Write("Export a store's orders to a file.", exportOrders, holon.WithNonDestructive(), holon.WithTask())
	app.Fn.Read("Orders placed in a store, oldest first.", orderPlaced, holon.WithNow(newestOrder))
	app.Fn.Read("How many orders a store has open.", openOrders)
	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

`WithTask` adds a way to start the function and takes nothing away: a plain call still works, and waits for the answer. After a change that no write function made, such as in a webhook, call `app.Changed(ctx)`, so that watchers and subscribers read again.

An app `shop` lists `reports` under `requires`, and `holon types generate` writes the package `reports` with `Client`, `Tasks`, `Watches` and `Events`. They take the session that `shop` opens when it starts:

```go
var session *mcp.ClientSession // session, err = holon.Connect(ctx, "reports") in main
```

### Starting a task

The ID of a task can go to the caller or into a database, and gives the task again later, in another request or process:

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

`Cancel` on the same task ends the `ctx` of `exportOrders`. The ID works for whoever started the task, through the same app.

Holon runs a task once at most and keeps it in memory. A task ends with the function's own answer or with one of `holon.ErrTaskCancelled`, `ErrTaskInterrupted` (a crash or a deploy cut it, so what it did is unknown), `ErrTaskTimedOut`, `ErrTaskLimit` and `ErrTaskGone`. Work that has to survive a crash belongs in a job queue of the app.

A deploy gives the calls that are running, tasks included, 50 seconds to finish. The `ctx` of those that are left then ends, and their functions have 3 seconds to clean up, with `context.WithoutCancel(ctx)` for what still needs one.

A start is refused only when Holon has no memory left for another task. Then nothing ran, so start it again later. Holon keeps a task's result for up to an hour, and drops the oldest ones sooner if it runs out of memory. A result may be 1 MiB as MCP sends it, which is about 500 KiB of data, because a value is sent twice, as text and as data. For more, return a link.

### Subscribing to events

Holon keeps no place for a subscriber, so `shop` saves its own. `loadCursor`, `saveCursor` and `reserveStock` are its own database code:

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

`shop` runs both in the background from when it starts, as itself and for no person: `go func() { log.Fatal(reserveNewOrders(holon.AsApp(ctx))) }()`.

Tasks and events need Holon in front of the app: under a plain local run, a start returns `holon.ErrNotATask`.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).
