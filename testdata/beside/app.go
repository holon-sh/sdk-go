// Package beside declares an app whose configuration is in the server.json beside this file.
package beside

import holon "github.com/holon-sh/sdk-go"

func App() *holon.App { return holon.NewApp(holon.AppConfig{}) }
