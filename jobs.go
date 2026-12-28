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

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TaskID is the ID of a task, from [NewTaskID]. Nobody can guess it, and it is of use only to the caller that it was made
// for: a declared function that takes one refuses it from anyone else.
type TaskID string

// NewTaskID makes the ID of a new task for the caller.
func NewTaskID(ctx context.Context) (TaskID, error) {
	owner, err := Owner(ctx)
	if err != nil {
		return "", err
	}
	random := make([]byte, 12)
	rand.Read(random)
	made := fmt.Sprintf("%x", random)
	return TaskID(made + ownerMark(made, owner)), nil
}

func ownerMark(made, owner string) string {
	sum := sha256.Sum256([]byte(made + ":" + owner))
	return fmt.Sprintf("%x", sum[:8])
}

// callersTaskID reads a TaskID among a function's arguments, and refuses one that was made for someone else.
func callersTaskID(ctx context.Context) *jsonv2.Unmarshalers {
	return jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *TaskID) error {
		id, err := d.ReadToken()
		if err != nil {
			return err
		}
		*dst = TaskID(id.String())
		owner, err := Owner(ctx)
		if made := min(24, len(*dst)); err == nil && string((*dst)[made:]) != ownerMark(string((*dst)[:made]), owner) {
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

type (
	findingKey struct{}
	// declinedKey carries the question that a person said no to, for the function that then cancels the job.
	declinedKey struct{}
)

// NewTaskQuestion returns the state of a job that waits for a person's answer. Call it when the work starts to wait, and
// store what it returns with the job.
func NewTaskQuestion(ctx context.Context, question string) TaskState {
	state := TaskState{Status: TaskInputRequired, Question: question}
	if ctx.Value(findingKey{}) == nil {
		state.QuestionID = rand.Text()
	}
	return state
}

// key names the question in a task's inputRequests.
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
		t.jobs = jobsOf[ID, Job](get.fn)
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
	o := &offered{name: name, description: description, effect: t.start.effect, output: j.taken}
	input, validate, err := inputSchema[Answer](name)
	if err == nil && j.get.inSchema != nil {
		o.answer, err = j.answerTo(name, reflect.TypeFor[Answer](), input)
	}
	if o.answer != nil {
		o.answer.update = o
		o.inSchema = o.answer.whole
		validate, err = compileSchema(o.inSchema, name+" input", "holon://"+name+"/in.json")
	}
	o.decode = func(ctx context.Context, raw json.RawMessage, _ *bool) (any, error) {
		ref, err := j.decode(ctx, validate, raw)
		if err != nil {
			return nil, err
		}
		given := reply{ref: ref}
		if err := json.Unmarshal(raw, &given); err != nil {
			return nil, err
		}
		given.answer, err = decodeAndValidate[Answer](ctx, nil, raw, inputUnmarshalers)
		return given, err
	}
	o.run = func(ctx context.Context, in any) (any, error) {
		given := in.(reply)
		job, _, err := j.asked(ctx, name, given)
		if err != nil {
			return nil, err
		}
		return j.goesOn(), fn(context.WithoutCancel(ctx), job.(Job), given.answer.(Answer))
	}
	j.updates[name] = o
	t.start.followers = append(t.start.followers, o)
	t.start.app.add(o, fn == nil, err)
	return t
}

// Cancel declares the function that stops the work of a job. It runs only for a job that has not ended.
func (t *TaskFn[Job]) Cancel(name, description string, fn func(context.Context, Job) error) *TaskFn[Job] {
	j, err := t.jobs, error(nil)
	if j.cancel != nil {
		err = fmt.Errorf("holon: %s: the task has a Cancel, %s", name, j.cancel.name)
	}
	j.cancel = j.byID(name, description, t.start.effect, j.taken, func(ctx context.Context, job any, state TaskState) (any, error) {
		if state.Status != TaskWorking && state.Status != TaskInputRequired {
			return nil, errEnded
		}
		if declined, ok := ctx.Value(declinedKey{}).(TaskState); ok && state != declined {
			return nil, errNotAsked
		}
		return j.goesOn(), fn(context.WithoutCancel(ctx), job.(Job))
	})
	t.start.followers = append(t.start.followers, j.cancel)
	t.start.app.add(j.cancel, fn == nil, err)
	return t
}

// Result declares the function that returns what a completed job made, where that is not the job itself.
func (t *TaskFn[Job]) Result[Out any](name, description string, fn func(context.Context, Job) (Out, error)) *TaskFn[Job] {
	j := t.jobs
	out, err := outputOf[Out](name)
	if j.result != nil {
		err = fmt.Errorf("holon: %s: the task has a Result, %s", name, j.result.name)
	}
	j.result = j.byID(name, description, effectRead, out, func(ctx context.Context, job any, state TaskState) (any, error) {
		switch state.Status {
		case TaskCompleted:
			return fn(ctx, job.(Job))
		case TaskWorking:
			return nil, &ToolError{Message: strings.TrimSuffix("It is still running: "+state.Message, ": ")}
		case TaskFailed:
			return nil, &ToolError{Message: state.Message}
		case TaskCancelled:
			return nil, &ToolError{Message: "It was cancelled."}
		}
		return nil, &ToolError{Message: j.waits(state)}
	})
	t.start.app.add(j.result, fn == nil, err)
	return t
}

var (
	errEnded    = &ToolError{Message: "It has already ended."}
	errNotAsked = &ToolError{Message: "It waits for no answer."}
)

// jobs is what an app keeps of a kind of job: the read that finds one by its ID, and the functions of its tasks.
type jobs struct {
	get       *offered
	id        string // the JSON name of a job's TaskID
	decode    func(ctx context.Context, validate func(json.RawMessage) error, raw json.RawMessage) (any, error)
	read      func(job any) (TaskID, TaskState)
	taken     output
	errNone   *ToolError
	errOthers *ToolError
	updates   map[string]*offered
	cancel    *offered
	result    *offered
}

func jobsOf[ID, Job any](get *offered) *jobs {
	ref, held := reflect.TypeFor[ID](), reflect.TypeFor[Job]()
	refID, _ := fieldOf[TaskID](ref)
	id, idAt := fieldOf[TaskID](held)
	_, stateAt := fieldOf[TaskState](held)
	taken, _ := outputOf[string](get.name)
	j := &jobs{
		get:       get,
		id:        id,
		taken:     taken,
		errNone:   &ToolError{Message: "You have no such " + id + "."},
		errOthers: &ToolError{Message: "It asks another question now. Look at it with " + get.name + "."},
		updates:   map[string]*offered{},
		decode: func(ctx context.Context, validate func(json.RawMessage) error, raw json.RawMessage) (any, error) {
			return decodeAndValidate[ID](ctx, validate, raw, inputUnmarshalers)
		},
		read: func(job any) (TaskID, TaskState) {
			value := reflect.ValueOf(job)
			return value.FieldByIndex(idAt).Interface().(TaskID), value.FieldByIndex(stateAt).Interface().(TaskState)
		},
	}
	out, err := outputOf[Job](get.name)
	if id == "" || refID != id || ref.NumField() != 1 || stateAt == nil {
		err = fmt.Errorf("holon: %s takes a struct whose one field is a TaskID, and %v has that field, by the same name, and a TaskState", get.name, held)
	}
	get.app.record(err)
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

func (j *jobs) goesOn() string {
	return "Taken. Look at how it goes on with " + j.get.name + "."
}

// byID makes a function that takes the ID of a job.
func (j *jobs) byID(name, description string, does effect, out output, run func(ctx context.Context, job any, state TaskState) (any, error)) *offered {
	return &offered{
		name: name, description: description, effect: does, inSchema: j.get.inSchema, output: out, decode: j.get.decode,
		run: func(ctx context.Context, in any) (any, error) {
			job, state, err := j.find(ctx, in)
			if err != nil {
				return nil, err
			}
			return run(ctx, job, state)
		},
	}
}

// find returns the caller's job that ref names, and how it is.
func (j *jobs) find(ctx context.Context, ref any) (any, TaskState, error) {
	job, err := j.get.run(context.WithValue(ctx, runningKey{}, running{j.get.name, effectRead}), ref)
	if err != nil {
		return nil, TaskState{}, err
	}
	state, err := j.state(job)
	return job, state, err
}

func (j *jobs) state(job any) (TaskState, error) {
	_, state := j.read(job)
	asks := state.Status == TaskInputRequired
	page, err := url.Parse(state.URL)
	switch {
	case !slices.Contains([]TaskStatus{TaskWorking, TaskInputRequired, TaskCompleted, TaskFailed, TaskCancelled}, state.Status):
		return state, fmt.Errorf("holon: a job has a TaskState with the Status %q", state.Status)
	case !asks && state != TaskState{Status: state.Status, Message: state.Message}:
		return state, fmt.Errorf("holon: a job that is %s has what is left of a question; set the whole TaskState", state.Status)
	case asks && (state.Question == "" || state.QuestionID == ""):
		return state, fmt.Errorf("holon: a job waits without a Question or a QuestionID; NewTaskQuestion makes both, when the work starts to wait and not in %s, which runs often", j.get.name)
	case state.URL != "" && (err != nil || !page.IsAbs() || state.Update != "" || j.cancel == nil):
		return state, fmt.Errorf("holon: %q has the URL %q, which needs to be a valid one, without an Update, and with a Cancel for a person who says no", state.Question, state.URL)
	case asks && state.URL == "" && j.updates[j.updateFor(state)] == nil:
		return state, fmt.Errorf("holon: %q names %q as the Update that takes its answer, and the task has %q", state.Question, state.Update, slices.Collect(maps.Keys(j.updates)))
	}
	return state, nil
}

func (j *jobs) updateFor(state TaskState) string {
	if len(j.updates) == 1 && state.Update == "" {
		for name := range j.updates {
			return name
		}
	}
	return state.Update
}

// waits is what a client reads that can't show its person what a job asks.
func (j *jobs) waits(state TaskState) string {
	switch {
	case state.URL != "":
		return "It waits for a person: " + state.Question + " They do that at " + state.URL
	case state.Status == TaskInputRequired:
		return "It waits for a person's answer: " + state.Question + " Ask them, then call " + j.updateFor(state) + "."
	}
	return ""
}

// asks is what a job with [TaskInputRequired] asks, as MCP writes it.
func (j *jobs) asks(state TaskState) *mcp.ElicitParams {
	if state.URL != "" {
		return &mcp.ElicitParams{Mode: "url", Message: state.Question, URL: state.URL}
	}
	return &mcp.ElicitParams{Mode: "form", Message: state.Question, RequestedSchema: j.updates[j.updateFor(state)].answer.form}
}

func (j *jobs) args(id string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{j.id: id})
	return raw
}

// pack is what the caller of start or get receives for the job that it returned.
func (j *jobs) pack(ctx context.Context, req *mcp.CallToolRequest, function *offered, job any) (*mcp.CallToolResult, error) {
	state, err := j.state(job)
	if err != nil {
		return nil, err
	}
	if client := req.ClientCapabilities(); function != j.get && client != nil && client.Extensions[tasksExtension] != nil {
		id, _ := j.read(job)
		ref, err := j.decode(ctx, nil, j.args(string(id)))
		if err == nil {
			_, _, err = j.find(ctx, ref)
		}
		if err != nil {
			return nil, fmt.Errorf("holon: %s, for the job that %s returned: %v", j.get.name, function.name, err)
		}
		return started(function.name, string(id)), nil
	}
	result, err := function.output.pack(ctx, job)
	if waits := j.waits(state); err == nil && waits != "" {
		result.Content = append(result.Content, &mcp.TextContent{Text: waits})
	}
	return result, err
}

// reply is what a caller sends to a function that takes an answer.
type reply struct {
	ref, answer any
	QuestionID  string `json:"question_id"`
	Question    string `json:"question"`
}

// asked returns the job if it still waits for update to take the answer to the question that given names.
func (j *jobs) asked(ctx context.Context, update string, given reply) (any, TaskState, error) {
	job, state, err := j.find(ctx, given.ref)
	switch {
	case err != nil:
	case state.Status != TaskInputRequired || state.URL != "":
		err = errNotAsked
	case j.updateFor(state) != update || state.QuestionID != given.QuestionID || state.Question != given.Question:
		err = j.errOthers
	}
	return job, state, err
}

// answer is how a person gives the answer that an update takes.
type answer struct {
	jobs     *jobs
	update   *offered
	field    string
	yesOrNo  bool
	flat     bool               // the form asks for the fields of the answer, a struct
	form     *jsonschema.Schema // what the person fills in, https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation
	whole    *jsonschema.Schema // what the function takes from a client that can't show the form
	unfilled *jsonschema.Schema // and from one that can
}

func (j *jobs) answerTo(name string, takes reflect.Type, input *jsonschema.Schema) (*answer, error) {
	refuse := func(why string) (*answer, error) { return nil, fmt.Errorf("holon: %s: %v %s", name, takes, why) }
	if takes.NumField() != 1 || input.Properties[jsonName(takes.Field(0))] == nil {
		return refuse("is not a struct with one field, the answer")
	}
	a := &answer{jobs: j, field: jsonName(takes.Field(0)), yesOrNo: takes.Field(0).Type.Kind() == reflect.Bool}
	given := *input.Properties[a.field]
	a.flat = given.Properties != nil
	switch {
	case !a.yesOrNo && takes.Field(0).Type.Kind() != reflect.Pointer:
		return refuse("holds neither a bool nor a pointer, which is nil when the person declines")
	case slices.ContainsFunc([]string{j.id, "question_id", "question"}, func(name string) bool { return strings.EqualFold(name, a.field) }):
		return refuse("needs another name than " + a.field)
	case strings.EqualFold(j.id, "question_id") || strings.EqualFold(j.id, "question"):
		return refuse("answers a question of a job, whose ID needs another name than " + j.id)
	}
	a.form = &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}}
	if !a.yesOrNo {
		asks, required := map[string]*jsonschema.Schema{a.field: &given}, []string{a.field}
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
	unfilled := *j.get.inSchema
	unfilled.Properties = map[string]*jsonschema.Schema{
		j.id:          j.get.inSchema.Properties[j.id],
		"question_id": {Type: "string", Description: "The ID of the question, from the job's state."},
		"question":    {Type: "string", Description: "The question, word for word. A person answers it, not you."},
	}
	unfilled.Required = []string{j.id, "question_id", "question"}
	whole := unfilled
	whole.Properties = maps.Clone(unfilled.Properties)
	whole.Properties[a.field] = &given
	whole.Required = append(slices.Clone(unfilled.Required), a.field)
	unfilled.PropertyOrder, whole.PropertyOrder = unfilled.Required, whole.Required
	a.unfilled, a.whole = &unfilled, &whole
	return a, nil
}

// from writes the person's answer to a form among the arguments of the function that takes it.
func (a *answer) from(said *mcp.ElicitResult, arguments map[string]any) {
	switch {
	case a.yesOrNo:
		arguments[a.field] = said.Action == "accept"
	case said.Action != "accept":
		arguments[a.field] = nil
	case a.flat:
		whole := map[string]any{}
		maps.Copy(whole, said.Content)
		arguments[a.field] = whole
	default:
		delete(arguments, a.field)
		if value := said.Content[a.field]; value != nil {
			arguments[a.field] = value
		}
	}
}

// ask serves a call of the function that takes the answer. Where the client can show a form, the person fills in the answer
// in place of the agent.
func (a *answer) ask(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !shows(req.ClientCapabilities(), "form") {
		return a.update.call(ctx, req)
	}
	var arguments map[string]any
	if err := json.Unmarshal(req.Params.Arguments, &arguments); err != nil {
		return nil, &ToolError{Message: "Input validation error: " + err.Error()}
	}
	id, _ := arguments["question_id"].(string)
	said, _ := req.Params.InputResponses[id].(*mcp.ElicitResult)
	if said != nil && said.Action == "cancel" {
		return nil, &ToolError{Message: "Nobody answered, so it still waits."}
	}
	a.from(cmp.Or(said, &mcp.ElicitResult{Action: "decline"}), arguments)
	filled, err := json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	if said != nil {
		req.Params.Arguments = filled
		return a.update.call(ctx, req)
	}
	in, err := a.update.decode(ctx, filled, nil)
	if err != nil {
		return nil, err
	}
	_, state, err := a.jobs.asked(ctx, a.update.name, in.(reply))
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{id: a.jobs.asks(state)}}, nil
}

// shows reports whether a client can show its person a form, or open a URL for them.
func shows(client *mcp.ClientCapabilities, mode string) bool {
	if client == nil || client.Elicitation == nil {
		return false
	}
	if mode == "url" {
		return client.Elicitation.URL != nil
	}
	return client.Elicitation.Form != nil || client.Elicitation.URL == nil
}

// fitted lists each function as the client gets it.
func (a *App) fitted(tools []*mcp.Tool, client *mcp.ClientCapabilities) []*mcp.Tool {
	listed := slices.Clone(tools)
	for i, tool := range listed {
		declared, _ := a.declared.Load(tool.Name)
		function, ok := declared.(*offered)
		if !ok {
			continue
		}
		variant := *tool
		if function.answer != nil && shows(client, "form") {
			variant.InputSchema = function.answer.unfilled
		}
		if j := function.jobs; j != nil && j.get != function && j.result != nil && client != nil && client.Extensions[tasksExtension] != nil {
			variant.OutputSchema = j.result.output.schema
		}
		listed[i] = &variant
	}
	return listed
}
