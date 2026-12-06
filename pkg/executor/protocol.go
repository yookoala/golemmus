package executor

import "encoding/json"

type rpcRequest struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type PingResult struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	HomeDir string `json:"home_dir"`
}

type sessionCredentials struct {
	SessionID string `json:"session_id,omitempty"`
	AgentID   string `json:"agent_id"`
	Password  string `json:"password"`
}

type createSessionParams struct {
	AgentID  string `json:"agent_id"`
	Password string `json:"password"`
	WorkDir  string `json:"work_dir"`
}

type closeSessionParams struct {
	sessionCredentials
}

type directoryParams struct {
	Prefix string `json:"prefix,omitempty"`
	Path   string `json:"path,omitempty"`
}

type directoryResult struct {
	Entries     []string `json:"entries"`
	ExactExists bool     `json:"exact_exists"`
}

type execToolParams struct {
	sessionCredentials
	CallID   string            `json:"call_id"`
	ToolName string            `json:"tool_name"`
	Input    string            `json:"input"`
	WorkDir  string            `json:"work_dir,omitempty"`
	Security *SecuritySnapshot `json:"security,omitempty"`
}

type cancelCallParams struct {
	sessionCredentials
	CallID string `json:"call_id"`
}

type startBashParams struct {
	sessionCredentials
	Command  string            `json:"command"`
	WorkDir  string            `json:"work_dir,omitempty"`
	Security *SecuritySnapshot `json:"security,omitempty"`
}

type startBashResult struct {
	JobID string `json:"job_id"`
}

type readBashParams struct {
	sessionCredentials
	JobID   string `json:"job_id"`
	FromSeq int64  `json:"from_seq"`
	WaitMS  int64  `json:"wait_ms,omitempty"`
}

type terminateBashParams struct {
	sessionCredentials
	JobID string `json:"job_id"`
}
