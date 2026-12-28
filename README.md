# Holon Go SDK

[![CI](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-holonlabs.ai-blue)](https://holonlabs.ai/docs/)
[![Go Reference](https://pkg.go.dev/badge/github.com/holon-sh/sdk-go.svg)](https://pkg.go.dev/github.com/holon-sh/sdk-go)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Apache 2.0 License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)
[![Discord](https://img.shields.io/badge/Discord-join-5865F2?logo=discord&logoColor=white)](https://discord.gg/jXExyBdy)

**Write a function once. Agents and traditional apps can both call it.**

Holon turns a function into a tool that agents such as Claude and ChatGPT can use, and into a typed client for your web pages and other services. There's no separate API to write for either.

```go
// server.go
package main

import (
	"context"
	"log"

	holon "github.com/holon-sh/sdk-go"
)

type Product struct {
	Item string `json:"item"`
}

var prices = map[string]int{"tea": 450}

func priceOf(_ context.Context, in Product) (int, error) {
	cents, ok := prices[in.Item]
	if !ok {
		return 0, &holon.ToolError{Message: in.Item + " is not on sale."}
	}
	return cents, nil
}

func order(ctx context.Context, in Product) error {
	if _, err := priceOf(ctx, in); err != nil {
		return err
	}
	log.Println("New order:", in.Item)
	return nil
}

func main() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/shop",
		Version:     "0.1.0",
		Description: "A shop",
	})
	app.Fn.Read("price_of", "Look up what an item costs, in cents.", priceOf)
	app.Fn.Write("order", "Order an item.", holon.Void(order))
	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

That is a whole app. Holon describes each function to its callers from its name, description and Go types, and checks what they send against those types. `app.Fn.Read` declares a function that changes nothing. `app.Fn.Write` declares one that can change something, so agents may ask the person before they call it.

## Get started

```sh
curl -fsSL https://holonlabs.ai/install.sh | sh
holon init shop --lang go
cd shop
holon login https://<team>.holon.tools
holon dev
```

This makes an app with one function and a web page, and runs it in the cloud. `<team>.holon.tools` is your address in Holon Cloud, which is in early access: [request yours](https://holon.tools/). An app is also a standard [MCP](https://modelcontextprotocol.io) server, so you can run it yourself with `go run .`.

In a module you already have, run `go get github.com/holon-sh/sdk-go@latest`.

## Call it from anywhere

**An agent** needs only the app's address. For example, in Claude Code:

```sh
claude mcp add --transport http shop https://<team>.holon.tools/mcp/shop
```

**A web page** calls the same functions through [`holon-ui`](https://github.com/holon-sh/sdk-ui):

```ts
import { connect } from "#holon-ui";

const { app } = await connect();
const cents = await app.price_of({ item: "tea" });
```

**Another app or service** gets a typed client, in Go, TypeScript or Python:

```go
session, err := holon.Connect(ctx, "shop")
if err != nil {
	return err
}
defer session.Close()

client := shop.Client{Caller: session}
cents, err := client.PriceOf(ctx, shop.PriceOfInput{Item: "tea"})
```

Name the apps you call in `server.json`, and `holon check` [generates their clients](https://holonlabs.ai/docs/types/) and checks every call. A wrong function name or argument doesn't compile. This works for any MCP server, not only for Holon apps. A service that runs outside Holon sets `SHOP_MCP_URL` to the app's address.

## Run it in the cloud

`holon dev` runs your app in the cloud and gives it a URL. Each save goes to the app that is already running, so there's no image to build and no deploy to wait for.

`holon deploy` puts it in production, at an address that stays the same. A deployed app keeps running, so a call doesn't wait for it to start.

## What else a function can do

- **[Know who is calling](https://holonlabs.ai/docs/identity-and-authorization/).** Holon signs people in and tells the function which person or app called. Calls to other apps are made for the same person.
- **[Ask before it runs](https://holonlabs.ai/docs/#ask-before-running).** The person confirms, in the agent or in the browser.
- **[Keep callers up to date](https://holonlabs.ai/docs/#live-updates).** Callers can watch a read or subscribe to events instead of asking again and again.
- **[Work in the background](https://holonlabs.ai/docs/#tasks).** Callers can start a long task, leave, and come back for the result.
- **[Take and return files](https://holonlabs.ai/docs/#files).**
- **[Be tested](https://holonlabs.ai/docs/#tests)** as any person or app you name, without a server.

## Learn more

- [Build an app](https://holonlabs.ai/docs/build-an-app/), a tutorial
- [Documentation](https://holonlabs.ai/docs/)
- [API reference](https://pkg.go.dev/github.com/holon-sh/sdk-go), with every function, option and type of this SDK
- [Discord](https://discord.gg/jXExyBdy), for questions and what you're building
