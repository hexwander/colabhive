package browserbridge

import _ "embed"

//go:embed assets/colab-page-agent.js
var pageAgentJS []byte

// PageAgentJS returns a copy of the shared Colab page agent script.
// The desktop CDP host injects it via Page.addScriptToEvaluateOnNewDocument; the
// companion extension injects the same file as its MAIN-world bridge script.
func PageAgentJS() []byte {
	return append([]byte(nil), pageAgentJS...)
}

// PageAgentSize reports the embedded script size (used by status/diagnostics tests).
func PageAgentSize() int {
	return len(pageAgentJS)
}
