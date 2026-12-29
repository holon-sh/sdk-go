package holon_test

import (
	"context"
	"log"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// subscribers returns the [holon.Principal.Subject] of each person who asked this app for a daily report.
func subscribers(ctx context.Context) ([]holon.Subject, error) { return nil, ctx.Err() }

// Nobody's request is running when a daily report is due, so each call says whom it is for.
func ExampleActAs() {
	ctx := context.Background()
	reports, err := holon.Connect(ctx, "reports")
	if err != nil {
		log.Fatal(err)
	}
	defer reports.Close()

	for range time.Tick(24 * time.Hour) {
		subjects, err := subscribers(ctx)
		if err != nil {
			log.Print(err)
		}
		for _, subject := range subjects {
			_, err := reports.CallTool(holon.ActAs(ctx, subject), &mcp.CallToolParams{Name: "send_report"})
			if err != nil {
				log.Print(err)
			}
		}
	}
}
