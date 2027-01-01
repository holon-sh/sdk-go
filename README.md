# Holon Go SDK

[![CI](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/holon-sh/sdk-go/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-holonlabs.ai-blue)](https://holonlabs.ai/docs/)
[![Go Reference](https://pkg.go.dev/badge/github.com/holon-sh/sdk-go.svg)](https://pkg.go.dev/github.com/holon-sh/sdk-go)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/doc/install)
[![Apache 2.0 License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)

Holon allows functions to be usable by both agents (e.g. Claude, ChatGPT) *and* web apps and other services.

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
		return 0, &holon.FnError{Message: in.Item + " is not on sale."}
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

That is a whole app. Holon describes each function to its callers from its name, description and Go types, and checks what they send against those types.

What the app needs from Holon goes in its `AppConfig` too, such as its settings, the hosts it connects to and the apps it calls:

```go
Settings: []holon.Setting{{Name: "STRIPE_KEY", Description: "Key of the Stripe account", IsRequired: true, IsSecret: true}},
Egress:   []holon.EgressDestination{{Host: "api.stripe.com", Ports: []int32{443}}},
Requires: map[string]holon.Requirement{"warehouse": {}},
```

## Get started

```sh
curl -fsSL https://holonlabs.ai/install.sh | sh
holon init shop --lang go
cd shop
holon login https://<team>.holon.tools
holon dev
```

This makes an app with one function and a web page, and runs it in the cloud. `<team>.holon.tools` is your address in Holon Cloud, which is in early access: [request yours](https://holon.tools/). An app is also a standard [MCP](https://modelcontextprotocol.io) server, so you can run it yourself with `go run .`.

In a module you already have, run `holon init`.

## Call it from anywhere

Holon exposes `https://<team>.holon.tools/mcp`, which any agent can use.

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

client := shop.Client{Caller: session}
cents, err := client.PriceOf(ctx, shop.PriceOfInput{Item: "tea"})
```

`holon check` [generates clients](https://holonlabs.ai/docs/types/) and checks every call. This works for any MCP server, not only for Holon apps.

From a worker or service outside Holon, connect directly to an installation's origin with OAuth 2.0 `client_credentials`:

```go
session, err := holon.Connect(ctx, "shop",
	holon.WithOrigin("https://<team>.holon.tools"),
	holon.WithClientCredentials(holon.ClientCredentials{
		Issuer:       issuer,
		ClientID:     clientID,
		ClientSecret: clientSecret,
	}),
)
```

## Run it in the cloud

`holon dev` runs your app in the cloud and gives it a URL. `holon deploy` puts it in production.

## What else a function can do

- **[Know who is calling](https://holonlabs.ai/docs/identity-and-authorization/).** Holon signs people in and tells the function which person or app called. Calls to other apps are made for the same person.
- **[Ask before it runs](https://holonlabs.ai/docs/#ask-before-running).** The person confirms, in the agent or in the browser.
- **[Keep callers up to date](https://holonlabs.ai/docs/#live-updates).** Callers can watch a read or subscribe to events instead of asking again and again.
- **[Work in the background](https://holonlabs.ai/docs/#tasks).** Callers can start a long task, leave, and come back for the result.
- **[Take and return files](https://holonlabs.ai/docs/#files).**
- **[Be tested](https://holonlabs.ai/docs/#tests)** as any person or app you name, without a server.
