package holon

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TaskID is the ID of a task, from [NewTaskID] or [TaskIDOf]. Nobody can guess it, and it is of use only to the caller
// that it was made for: a declared function that takes one refuses it from anyone else.
type TaskID string

// NewTaskID makes the ID of a new task for the caller.
func NewTaskID(ctx context.Context) (TaskID, error) { return TaskIDOf(ctx, time.Now(), uuid.New()) }

// TaskIDOf returns the ID, for the caller, of a job that the app keeps under a random UUID, such as one that a schedule
// started. It is the same each time, so the app need not keep it: [TaskID.UUID] finds the job. Call it only for a job that
// the caller may see.
func TaskIDOf(ctx context.Context, started time.Time, id uuid.UUID) (TaskID, error) {
	owner, err := Owner(ctx)
	if err != nil {
		return "", err
	}
	made := fmt.Sprintf("%d:%s", started.UnixMilli(), id)
	return TaskID(made + ownerMark(made, owner)), nil
}

// UUID returns the UUID that [TaskIDOf] was given.
func (id TaskID) UUID() uuid.UUID {
	_, made, _ := strings.Cut(string(id), ":")
	parsed, _ := uuid.Parse(made[:max(0, len(made)-16)])
	return parsed
}

func ownerMark(made, owner string) string {
	sum := sha256.Sum256([]byte(made + ":" + owner))
	return fmt.Sprintf("%x", sum[:8])
}

func callersTaskID(ctx context.Context) *jsonv2.Unmarshalers {
	return jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *TaskID) error {
		id, err := d.ReadToken()
		if err != nil {
			return err
		}
		*dst = TaskID(id.String())
		owner, err := Owner(ctx)
		if made := max(0, len(*dst)-16); err == nil && string((*dst)[made:]) != ownerMark(string((*dst)[:made]), owner) {
			err = errors.New("you have none with this ID")
		}
		return err
	})
}

// TaskState is how the work of a job is. A job has one, and is stored with it. Assign the whole TaskState when it changes.
type TaskState struct {
	Status  TaskStatus `json:"status" enum:"working,input_required,completed,failed,cancelled"`
	Message string     `json:"message,omitempty"` // how far working work is, or why it failed

	// Question is what a job with [TaskInputRequired] asks a person.
	Question string `json:"question,omitempty"`
	// QuestionID tells this question from every other one of the job. [NewTaskQuestion] makes one. A get that works the
	// state out from another system gives it, a new one each time the job asks. Other words, or another URL, are another
	// question.
	QuestionID string `json:"question_id,omitempty"`
	// Update names the function that takes the answer, for a task that has several.
	Update string `json:"update,omitempty"`
	// URL is a page where the person does what Question asks, such as signing in. No function gets an answer then, because
	// the page changes the job. The task needs a Cancel, which runs when the person says no.
	URL string `json:"url,omitempty"`
}

type findingKey struct{}

// NewTaskQuestion returns the state of a job that waits for a person's answer. Call it when the work starts to wait, and
// store what it returns with the job.
func NewTaskQuestion(ctx context.Context, question string) TaskState {
	state := TaskState{Status: TaskInputRequired, Question: question}
	if ctx.Value(findingKey{}) == nil {
		state.QuestionID = rand.Text()
	}
	return state
}

func (s TaskState) key() string {
	told, _ := json.Marshal([]string{s.QuestionID, s.Question, s.URL})
	return fmt.Sprintf("%x", sha256.Sum256(told))[:16]
}

// Task declares a task on start, the function that starts its work. start returns the job at once, and the work goes on:
// its context, and that of the functions declared here, does not end when it returns.
//
// get returns a job by its ID, or nil when there is none. ID is a struct whose one field is a [TaskID]. Job is a struct
// with that field, by the same name, and one that is a [TaskState].
//
// A client that knows MCP's tasks gets a [task], and asks for it, answers it and cancels it with MCP's own calls. Any other
// client gets the job, and does the same through the functions that belong to the task, which are ordinary functions of the
// app. Tasks with the same get share them.
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func (a *App) Task[In, ID, Job any](start Callable[In, Job], get *ReadFn[ID, *Job]) *TaskFn[Job] {
	t := &TaskFn[Job]{start: start.callable(*new(In), *new(Job)), jobs: get.fn.jobs}
	if t.jobs == nil {
		t.jobs = jobsOf[ID, Job](get.fn, t.start.output)
	}
	run := t.start.run
	t.start.mutate(func() {
		t.start.jobs = t.jobs
		t.start.run = func(ctx context.Context, in any) (any, error) { return run(context.WithoutCancel(ctx), in) }
	})
	return t
}

// TaskFn declares the functions that belong to a task. Each gets the job as get returned it a moment ago. Another call may
// have changed it since, so write only where its [TaskState] is still the same.
type TaskFn[Job any] struct {
	start *offered
	jobs  *jobs
}

// Update declares the function that stores a person's answer to a job with [TaskInputRequired]. Answer is a struct with one
// field: a bool that is true when the person says yes, or a pointer that is nil when the person declines. Where the client
// can show a form, the person fills in the answer, and the agent can't. A task may have several, for questions of several
// kinds.
func (t *TaskFn[Job]) Update[Answer any](name, description string, fn func(context.Context, Job, Answer) error) *TaskFn[Job] {
	j := t.jobs
	another := &ToolError{Message: "It asks another question now. Look at it with " + j.get.name + "."}
	o := &offered{name: name, description: description}
	input, validate, err := inputSchema[Answer](name)
	if err == nil && j.get.inSchema != nil {
		validate, err = j.answered(o, reflect.TypeFor[Answer](), input)
	}
	o.decode = func(ctx context.Context, raw json.RawMessage, _ *bool) (any, error) {
		var sent map[string]any
		if err := json.Unmarshal(raw, &sent); err != nil {
			return nil, &ToolError{Message: "Input validation error: " + err.Error()}
		}
		id, _ := json.Marshal(map[string]any{j.id: sent[j.id]})
		found, err := j.decode(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		held := found.(*heldJob)
		switch {
		case held.state.Status != TaskInputRequired || held.state.URL != "":
			return nil, &ToolError{Message: "It waits for no answer."}
		case j.updateFor(held.state) != o:
			return nil, another
		}
		held.arguments = raw
		return held, nil
	}
	o.ask = func(_ context.Context, req *mcp.CallToolRequest, in any) (*mcp.CallToolResult, error) {
		if !shows(req.ClientCapabilities(), "form") {
			return nil, nil
		}
		held := in.(*heldJob)
		key := held.state.key()
		said, _ := req.Params.InputResponses[key].(*mcp.ElicitResult)
		switch {
		case said == nil:
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{key: j.asks(held.state)}}, nil
		case said.Action == "cancel":
			return nil, &ToolError{Message: "Nobody answered, so it still waits."}
		}
		return nil, j.answer(held, said)
	}
	j.updates[name] = o
	return t.changes(o, fn == nil, err, func(ctx context.Context, held *heldJob) error {
		answer, err := decodeAndValidate[Answer](ctx, validate, held.arguments, inputUnmarshalers)
		if err != nil {
			return err
		}
		var asked struct {
			ID       string `json:"question_id"`
			Question string `json:"question"`
		}
		_ = json.Unmarshal(held.arguments, &asked)
		if asked.ID != held.state.QuestionID || asked.Question != held.state.Question {
			return another
		}
		return fn(ctx, held.job.(Job), answer)
	})
}

// Cancel declares the function that stops the work of a job. It runs only for a job that has not ended.
func (t *TaskFn[Job]) Cancel(name, description string, fn func(context.Context, Job) error) *TaskFn[Job] {
	j, err := t.jobs, error(nil)
	if j.cancel != nil {
		err = fmt.Errorf("holon: %s: the task has a Cancel, %s", name, j.cancel.name)
	}
	j.cancel = &offered{name: name, description: description, inSchema: j.get.inSchema, decode: j.decode}
	return t.changes(j.cancel, fn == nil, err, func(ctx context.Context, held *heldJob) error {
		if held.ended() {
			return &ToolError{Message: "It has already ended."}
		}
		return fn(ctx, held.job.(Job))
	})
}

func (t *TaskFn[Job]) changes(o *offered, missing bool, err error, run func(context.Context, *heldJob) error) *TaskFn[Job] {
	taken := "Taken. Look at how it goes on with " + t.jobs.get.name + "."
	o.effect = t.start.effect
	o.output, _ = outputOf[string](o.name)
	o.run = func(ctx context.Context, in any) (any, error) {
		return taken, run(context.WithoutCancel(ctx), in.(*heldJob))
	}
	t.start.followers = append(t.start.followers, o)
	t.start.app.add(o, missing, err)
	return t
}

// Result declares the function that returns what a completed job made, where that is not the job itself.
func (t *TaskFn[Job]) Result[Out any](name, description string, fn func(context.Context, Job) (Out, error)) *TaskFn[Job] {
	j := t.jobs
	out, err := outputOf[Out](name)
	if j.result != nil {
		err = fmt.Errorf("holon: %s: the task has a Result, %s", name, j.result.name)
	}
	j.result = &offered{name: name, description: description, inSchema: j.get.inSchema, output: out, decode: j.decode}
	j.result.run = func(ctx context.Context, in any) (any, error) {
		held := in.(*heldJob)
		state := held.state
		switch state.Status {
		case TaskCompleted:
			return fn(ctx, held.job.(Job))
		case TaskCancelled:
			state.Message = "It was cancelled."
		}
		return nil, &ToolError{Message: cmp.Or(j.waits(state), state.Message)}
	}
	t.start.app.add(j.result, fn == nil, err)
	return t
}

type jobs struct {
	get     *offered
	id      string
	idAt    []int
	stateAt []int
	errNone *ToolError
	updates map[string]*offered
	cancel  *offered
	result  *offered
}

type heldJob struct {
	job       any
	id        TaskID
	state     TaskState
	arguments json.RawMessage
}

func (h *heldJob) ended() bool {
	return h.state.Status != TaskWorking && h.state.Status != TaskInputRequired
}

func jobsOf[ID, Job any](get *offered, out output) *jobs {
	ref, held := reflect.TypeFor[ID](), reflect.TypeFor[Job]()
	j := &jobs{get: get, updates: map[string]*offered{}}
	j.id, j.idAt = fieldOf[TaskID](held)
	_, j.stateAt = fieldOf[TaskState](held)
	j.errNone = &ToolError{Message: "You have no such " + j.id + "."}
	if refID, _ := fieldOf[TaskID](ref); j.id == "" || refID != j.id || ref.NumField() != 1 || j.stateAt == nil {
		get.app.record(fmt.Errorf("holon: %s takes a struct whose one field is a TaskID, and %v has that field, by the same name, and a TaskState", get.name, held))
	}
	find := get.run
	get.mutate(func() {
		get.jobs, get.output = j, out
		get.run = func(ctx context.Context, in any) (any, error) {
			job, err := find(context.WithValue(ctx, findingKey{}, true), in)
			if err != nil {
				return nil, err
			}
			if found := job.(*Job); found != nil {
				return *found, nil
			}
			return nil, j.errNone
		}
	})
	return j
}

func fieldOf[Field any](holder reflect.Type) (name string, at []int) {
	if holder.Kind() == reflect.Struct {
		for _, sf := range reflect.VisibleFields(holder) {
			if sf.IsExported() && sf.Type == reflect.TypeFor[Field]() {
				return jsonName(sf), sf.Index
			}
		}
	}
	return "", nil
}

func (j *jobs) decode(ctx context.Context, raw json.RawMessage, _ *bool) (any, error) {
	ref, err := j.get.decode(ctx, raw, nil)
	if err != nil {
		return nil, err
	}
	return j.find(ctx, ref)
}

func (j *jobs) find(ctx context.Context, ref any) (*heldJob, error) {
	job, err := j.get.do(ctx, ref)
	if err != nil {
		return nil, err
	}
	return j.held(job)
}

func (j *jobs) look(ctx context.Context, id string) (*heldJob, error) {
	raw, _ := json.Marshal(map[string]string{j.id: id})
	ref, err := j.get.decode(ctx, raw, nil)
	if err != nil {
		return nil, j.errNone
	}
	return j.find(ctx, ref)
}

func (j *jobs) held(job any) (*heldJob, error) {
	value := reflect.ValueOf(job)
	state := value.FieldByIndex(j.stateAt).Interface().(TaskState)
	asks := state.Status == TaskInputRequired
	page, err := url.Parse(state.URL)
	switch {
	case !slices.Contains([]TaskStatus{TaskWorking, TaskInputRequired, TaskCompleted, TaskFailed, TaskCancelled}, state.Status):
		return nil, fmt.Errorf("holon: a job has a TaskState with the Status %q", state.Status)
	case !asks && state != TaskState{Status: state.Status, Message: state.Message}:
		return nil, fmt.Errorf("holon: a job that is %s has what is left of a question; set the whole TaskState", state.Status)
	case asks && (state.Question == "" || state.QuestionID == ""):
		return nil, fmt.Errorf("holon: a job waits without a Question or a QuestionID; NewTaskQuestion makes both, when the work starts to wait and not in %s, which runs often", j.get.name)
	case state.URL != "" && (err != nil || !page.IsAbs() || state.Update != "" || j.cancel == nil):
		return nil, fmt.Errorf("holon: %q has the URL %q, which needs to be a valid one, without an Update, and with a Cancel for a person who says no", state.Question, state.URL)
	case asks && state.URL == "" && j.updateFor(state) == nil:
		return nil, fmt.Errorf("holon: %q names %q as the Update that takes its answer, and the task has %q", state.Question, state.Update, slices.Collect(maps.Keys(j.updates)))
	}
	return &heldJob{job: job, id: value.FieldByIndex(j.idAt).Interface().(TaskID), state: state}, nil
}

func (j *jobs) updateFor(state TaskState) *offered {
	if len(j.updates) == 1 && state.Update == "" {
		for _, only := range j.updates {
			return only
		}
	}
	return j.updates[state.Update]
}

func (j *jobs) waits(state TaskState) string {
	switch {
	case state.Status == TaskWorking:
		return "It is still working, so don't start it again. Look at it later with " + j.get.name + "."
	case state.Status == TaskCompleted && j.result != nil:
		return "It is done. Get what it made with " + j.result.name + "."
	case state.URL != "":
		return "It waits for a person: " + state.Question + " They do that at " + state.URL
	case state.Status == TaskInputRequired:
		return "It waits for a person's answer: " + state.Question + " Ask them, then call " + j.updateFor(state).name + "."
	}
	return ""
}

func (j *jobs) asks(state TaskState) *mcp.ElicitParams {
	if state.URL != "" {
		return &mcp.ElicitParams{Mode: "url", Message: state.Question, URL: state.URL}
	}
	return &mcp.ElicitParams{Mode: "form", Message: state.Question, RequestedSchema: j.updateFor(state).answer.form}
}

func (j *jobs) pack(ctx context.Context, req *mcp.CallToolRequest, function *offered, job any) (*mcp.CallToolResult, error) {
	held, err := j.held(job)
	if err != nil {
		return nil, err
	}
	if client := req.ClientCapabilities(); function != j.get && client != nil && client.Extensions[tasksExtension] != nil {
		if _, err := j.look(ctx, string(held.id)); err != nil {
			return nil, fmt.Errorf("holon: %s, for the job that %s returned: %v", j.get.name, function.name, err)
		}
		return &mcp.CallToolResult{StructuredContent: taskOf(function.name+":"+string(held.id), "task")}, nil
	}
	result, err := function.output.pack(ctx, job)
	if waits := j.waits(held.state); err == nil && waits != "" {
		result.Content = append(result.Content, &mcp.TextContent{Text: waits})
	}
	return result, err
}

type answer struct {
	field    string
	yesOrNo  bool
	flat     bool
	form     *jsonschema.Schema // https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation
	unfilled *jsonschema.Schema
}

func (j *jobs) answered(o *offered, takes reflect.Type, input *jsonschema.Schema) (func(json.RawMessage) error, error) {
	refuse := func(why string) (func(json.RawMessage) error, error) {
		return nil, fmt.Errorf("holon: %s: %v %s", o.name, takes, why)
	}
	if takes.NumField() != 1 || input.Properties[jsonName(takes.Field(0))] == nil {
		return refuse("is not a struct with one field, the answer")
	}
	a := &answer{field: jsonName(takes.Field(0)), yesOrNo: takes.Field(0).Type.Kind() == reflect.Bool}
	if slices.ContainsFunc([]string{j.id, "question_id", "question"}, func(name string) bool { return strings.EqualFold(name, a.field) }) {
		return refuse("needs another name than " + a.field)
	}
	given := input.Properties[a.field]
	a.flat = given.Properties != nil
	if !a.yesOrNo && takes.Field(0).Type.Kind() != reflect.Pointer {
		return refuse("holds neither a bool nor a pointer, which is nil when the person declines")
	}
	a.form = &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}}
	if !a.yesOrNo {
		asks, required := input.Properties, []string{a.field}
		if a.flat {
			asks, required = given.Properties, given.Required
		}
		for name, prop := range asks {
			shown := *prop
			if types := slices.DeleteFunc(slices.Clone(prop.Types), func(each string) bool { return each == "null" }); len(types) == 1 {
				shown.Type, shown.Types = types[0], nil
			}
			primitive := slices.Contains([]string{"string", "number", "integer", "boolean"}, shown.Type)
			if !primitive || shown.Pattern != "" || !slices.Contains([]string{"", "email", "uri", "date", "date-time"}, shown.Format) {
				return refuse("asks for " + name + ", which a form can't: MCP's forms hold text, numbers, and yes or no")
			}
			a.form.Properties[name] = &shown
		}
		a.form.Required = required
		if given.Enum != nil {
			given.Enum = append(slices.Clone(given.Enum), nil)
		}
	}
	input.Properties[j.id] = j.get.inSchema.Properties[j.id]
	input.Properties["question_id"] = &jsonschema.Schema{Type: "string", Description: "The ID of the question, from the job's state."}
	input.Properties["question"] = &jsonschema.Schema{Type: "string", Description: "The question, word for word. A person answers it, not you."}
	input.Required = []string{j.id, "question_id", "question", a.field}
	input.PropertyOrder = input.Required
	a.unfilled, o.answer, o.inSchema = j.get.inSchema, a, input
	return compileSchema(input, o.name+" input", "holon://"+o.name+"/in.json")
}

func (j *jobs) answer(held *heldJob, said *mcp.ElicitResult) (err error) {
	a := j.updateFor(held.state).answer
	arguments := map[string]any{j.id: held.id, "question_id": held.state.QuestionID, "question": held.state.Question}
	switch {
	case a.yesOrNo:
		arguments[a.field] = said.Action == "accept"
	case said.Action != "accept":
		arguments[a.field] = nil
	case a.flat:
		whole := map[string]any{}
		maps.Copy(whole, said.Content)
		arguments[a.field] = whole
	case said.Content[a.field] != nil:
		arguments[a.field] = said.Content[a.field]
	}
	held.arguments, err = json.Marshal(arguments)
	return err
}

func shows(client *mcp.ClientCapabilities, mode string) bool {
	if client == nil || client.Elicitation == nil {
		return false
	}
	if mode == "url" {
		return client.Elicitation.URL != nil
	}
	return client.Elicitation.Form != nil || client.Elicitation.URL == nil
}

func (a *App) fitted(tools []*mcp.Tool, client *mcp.ClientCapabilities) []*mcp.Tool {
	var hasFiles, hasTasks bool
	if client != nil {
		_, hasFiles = file.Declared(client.Extensions)
		hasTasks = client.Extensions[tasksExtension] != nil
	}
	hasForm := shows(client, "form")
	listed := make([]*mcp.Tool, 0, len(tools))
	for _, tool := range tools {
		variant := *tool
		declared, _ := a.declared.Load(tool.Name)
		function, _ := declared.(*offered)
		if function != nil {
			if function.answer != nil && hasForm {
				variant.InputSchema = function.answer.unfilled
			}
			if j := function.jobs; j != nil && j.get != function && j.result != nil && hasTasks {
				variant.OutputSchema = j.result.output.schema
			}
		}
		if input, ok := variant.InputSchema.(*jsonschema.Schema); !hasFiles && ok && (function == nil || function.inline > 0) {
			takesFile := func(name string) bool {
				inline, _ := inlineBytes(input.Properties[name], name)
				return inline > 0
			}
			if slices.ContainsFunc(input.Required, takesFile) {
				continue
			}
			rest := *input
			rest.Properties = maps.Clone(input.Properties)
			maps.DeleteFunc(rest.Properties, func(name string, _ *jsonschema.Schema) bool { return takesFile(name) })
			variant.InputSchema = &rest
		}
		listed = append(listed, &variant)
	}
	return listed
}
