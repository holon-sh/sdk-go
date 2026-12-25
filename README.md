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

## Tasks, watching and events

A function is an ordinary function that returns its value. Two options say more about it:

```go
var (
	// A caller can start the function and collect the result later. The work goes on if the caller leaves.
	ExportOrders = app.Fn.Write("Export a store's orders to a file.", exportOrders,
		holon.WithNonDestructive(), holon.WithIdempotent(), holon.WithTask())

	// Each row the function returns is an event that callers can subscribe to.
	OrderPlaced = app.Fn.Read("Orders placed in a store, oldest first.", orderPlaced, holon.WithNow(newestOrder))
)

type PlacedIn struct {
	Store string       `json:"store"`
	Since holon.Cursor `json:"since,omitempty"` // the id of the last row the caller has
}

func orderPlaced(ctx context.Context, in PlacedIn) ([]Order, error) {
	return db.OrdersAfter(ctx, in.Store, in.Since, 100) // WHERE id > since ORDER BY id LIMIT 100
}

// newestOrder is where a new subscriber starts.
func newestOrder(ctx context.Context, in PlacedIn) (holon.Cursor, error) {
	return db.NewestOrderID(ctx, in.Store)
}
```

Every read can be watched with nothing declared. Watchers read again whenever a write function ends; call `app.Changed(ctx)` after a change made elsewhere, such as in a webhook.

`holon types generate` writes a client for each in the calling app, beside `Client`:

```go
// Start a task, and collect its result now or later, even from another process.
exports := shop.Tasks{Caller: session}.ExportOrders()
task, err := exports.Start(ctx, shop.ExportOrdersInput{Store: "sf"})
file, err := task.Result(ctx) // ctx ends the wait, not the work

task = exports.Get(savedID)
file, done, err := task.Poll(ctx)
err = task.Cancel(ctx)

// Keep an answer current.
for orders, err := range (shop.Watches{Caller: session}).Orders(ctx, shop.OrdersInput{Store: "sf"}) {
	if err != nil {
		return err
	}
	render(orders.Result)
}

// Get every event once, from now or from a saved cursor.
placed, err := shop.Events{Caller: session}.OrderPlaced(ctx, shop.OrderPlacedInput{Store: "sf", Since: new(string(saved))})
if err != nil {
	return err
}
save(placed.Cursor())
for event, err := range placed.All() {
	if err != nil {
		return err
	}
	reserveStock(event.Data)
	save(placed.Cursor())
}
```

Holon runs a task once at most and keeps it in memory. A task ends with the function's own answer or with one of `holon.ErrTaskCancelled`, `ErrTaskInterrupted` (a crash or a deploy cut it, so what it did is unknown), `ErrTaskTimedOut`, `ErrTaskLimit` and `ErrTaskGone`. Work that has to survive a crash belongs in a job queue of the app. Tasks and events need Holon in front of the app: under a plain local run, a start returns `holon.ErrNotATask`.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).
