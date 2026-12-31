package llm

// ImageTokens is what one attached image is counted as.
// ponytail: a fixed upper guess for a ~1 MP image; size it from the image
// dimensions if budgets for image-heavy sessions turn out wrong.
const ImageTokens = 1600

// EstimateTokens is about how many tokens n bytes of text are.
func EstimateTokens(n int) int { return (n + 3) / 4 }

// EstimateMessagesTokens estimates prompt tokens across messages (~4 bytes/token + framing).
// Reasoning counts only in the form that its provider wants back. Most get none
// of it, and a long conversation that was opened again was summarized for the
// size of thoughts that nobody is sent. Where they are, the first answer tells.
func EstimateMessagesTokens(messages []Message) int {
	total := 0
	for _, m := range messages {
		reasoning := 0
		if m.State != nil {
			reasoning = max(len(m.ReasoningContent), len(m.State.Data))
		}
		bytesCount := len(m.Content) + reasoning + len(m.ToolCallID)
		for _, tc := range m.ToolCalls {
			bytesCount += len(tc.ID) + len(tc.Name) + len(tc.Arguments) + 12
		}
		total += 6 + EstimateTokens(bytesCount) + len(m.Images)*ImageTokens
	}
	return total
}

// EstimateToolsTokens estimates prompt tokens consumed by tool JSON schemas.
func EstimateToolsTokens(specs []ToolSpec) int {
	total := 0
	for _, s := range specs {
		total += EstimateTokens(len(s.Name) + len(s.Description) + len(s.Parameters) + 24)
	}
	return total
}
