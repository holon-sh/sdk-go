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

Sessions can be shared across requests. Calls carry the requester's identity from `ctx` (valid for up to 5 minutes per request), or override it per call with `holon.ActAs(ctx, subject)` or `holon.AsApp(ctx)`. Pass `holon.WithActor(app)` only when calling on behalf of another app whose `mayAct` lists this app. Resource subscriptions (`Subscribe`) are not supported on shared sessions.

## Community

Ask questions and share what you're building on the [Holon Discord](https://discord.gg/jXExyBdy).
