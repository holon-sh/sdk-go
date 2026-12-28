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

## Functions, tasks, watching, and events

Declare functions on `app.Fn`, tasks on `app.Task`, and event sources on `app.Event`. Chain modifiers like `.NonDestructive()`, `.Idempotent()`, `.Confirm(...)`, `.Cancel(...)`, `.Page()`, and `.PageVisibility(...)` directly on the returned declaration.

```go
type StoreIn struct {
	Store string `json:"store"`
}

type OrderIn struct {
	ID int `json:"id"`
}

type Order struct {
	ID   int    `json:"id"`
	Item string `json:"item"`
}

type Export struct {
	CSV string `json:"csv"`
}

func main() {
	app := holon.NewApp(holon.AppConfig{}) // name, version, and description come from server.json
	app.Fn.Read("orders", "List the caller's orders in a store.", orders)
	app.Fn.Write("cancel_order", "Cancel one of the caller's orders.", holon.Void(cancelOrder)).
		Confirm(confirmCancel)
	app.Task.Write("export_orders", "Export the caller's orders in a store as CSV.", startExport, exportStatus).
		Cancel(stopExport).
		NonDestructive()
	app.Event("order_placed", "An order was placed in a store.", ordersAfter, newestOrder)
	log.Fatal(app.Serve(context.Background()))
}
```

An input is checked against its type's schema, and then by the type's `Validate() error` method if it has one. Callers see either error.

Tasks belong to the app: neither Holon nor this package keeps, retries, or ends them. Mint a random ID in `start`, record it with `holon.Owner(ctx)`, and check ownership in `status`. Callers with MCP task support get a task handle immediately; callers without MCP task support hold for up to 45 seconds before receiving a `"Still running. It goes on; do not start it again."` result.

After a change that no write function made, such as in a webhook, call `app.Changed(ctx)`, so that watchers and subscribers read again.

### Calling another app's tasks, watches, and events

Generated clients expose plain calls, task handles, watches, and events directly on `*Client`:

```go
// Plain call waits for the completed task result.
export, err := rep.ExportOrders(ctx, reports.ExportOrdersInput{Store: store})

// Or start, store the ID, and inspect or cancel later.
started, err := rep.StartExportOrders(ctx, reports.ExportOrdersInput{Store: store})
task := rep.ExportOrdersTask(started.ID())
state, err := task.Status(ctx)
if state.Status == holon.TaskWorking {
	err = task.Cancel(ctx)
}

// Watch a read for changes.
for current, err := range rep.WatchOrders(ctx, reports.OrdersInput{Store: store}) {
	if err != nil {
		return err
	}
	log.Printf("orders: %d", len(current))
}

// Subscribe to events with a persisted cursor.
since, err := rep.OrderPlacedNow(ctx, reports.OrderPlacedInput{Store: store})
for event, err := range rep.SubscribeOrderPlaced(ctx, reports.OrderPlacedInput{Store: store}, since) {
	if err != nil {
		return err
	}
	log.Printf("order %s: %s", event.ID, event.Data.Item)
	since = event.Cursor
}
```

Run background watchers and subscribers with `holon.AsApp(ctx)`. Do not exit on `holon.ErrNotBound`: `holon types generate` starts apps without dependency URLs configured.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).
