package holon

type ToolCall struct {
	App       string `json:"app"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}
