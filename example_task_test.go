package holon_test

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"

	holon "github.com/holon-sh/sdk-go"
)

// runs is opened before the app serves.
var runs *sql.DB

type Workflow struct {
	Name string `json:"name"`
}

type RunRef struct {
	RunID holon.TaskID `json:"run_id"`
}

type Run struct {
	RunID    holon.TaskID    `json:"run_id"`
	Workflow string          `json:"workflow"`
	State    holon.TaskState `json:"state"`
}

type Decision struct {
	Ship bool `json:"ship"`
}

func getRun(ctx context.Context, in RunRef) (*Run, error) {
	run := Run{RunID: in.RunID}
	var state []byte
	err := runs.QueryRowContext(ctx, "SELECT workflow, state FROM runs WHERE id = $1", in.RunID).Scan(&run.Workflow, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &run, cmp.Or(err, json.Unmarshal(state, &run.State))
}

func runWorkflow(ctx context.Context, in Workflow) (Run, error) {
	id, err := holon.NewTaskID(ctx)
	if err != nil {
		return Run{}, err
	}
	run := Run{RunID: id, Workflow: in.Name, State: holon.NewTaskQuestion(ctx, "Ship it?")}
	state, _ := json.Marshal(run.State)
	_, err = runs.ExecContext(ctx, "INSERT INTO runs (id, workflow, state) VALUES ($1, $2, $3)", id, in.Name, state)
	return run, err
}

// moveRun changes nothing if another call has changed the run since get read it.
func moveRun(ctx context.Context, run Run, status holon.TaskStatus) error {
	was, _ := json.Marshal(run.State)
	now, _ := json.Marshal(holon.TaskState{Status: status})
	_, err := runs.ExecContext(ctx, "UPDATE runs SET state = $1 WHERE id = $2 AND state = $3", now, run.RunID, was)
	return err
}

func answerRun(ctx context.Context, run Run, in Decision) error {
	if !in.Ship {
		return moveRun(ctx, run, holon.TaskCancelled)
	}
	return moveRun(ctx, run, holon.TaskCompleted)
}

func cancelRun(ctx context.Context, run Run) error {
	return moveRun(ctx, run, holon.TaskCancelled)
}

// The app keeps the work in its own database, so it survives a deploy.
func ExampleApp_Task() {
	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/workflow",
		Version:     "0.1.0",
		Description: "Runs workflows",
	})
	get := app.Fn.Read("get_run", "Look at a run.", getRun)
	run := app.Fn.Write("run_workflow", "Run a workflow once a person approves it.", runWorkflow)
	app.Task(run, get).
		Update("answer_run", "Answer a run that waits.", answerRun).
		Cancel("cancel_run", "Cancel a run.", cancelRun)

	if err := app.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
