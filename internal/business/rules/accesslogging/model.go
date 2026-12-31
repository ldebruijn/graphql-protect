package accesslogging

type accessLog struct {
	OperationName string         `json:"operationName,omitempty"`
	Variables     map[string]any `json:"variables,omitempty"`
	Payload       string         `json:"payload,omitempty"`
	Headers       map[string]any `json:"headers,omitempty"`
}

func (a *accessLog) WithOperationName(name string) {
	a.OperationName = name
}

func (a *accessLog) WithVariables(variables map[string]any) {
	a.Variables = variables
}

func (a *accessLog) WithPayload(payload string) {
	a.Payload = payload
}

func (a *accessLog) WithHeaders(headers map[string]any) {
	a.Headers = headers
}
