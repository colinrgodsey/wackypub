package agent

import (
	"encoding/json"
	"path/filepath"

	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

func estimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return EstimateTokens([]*genai.Content{genai.NewContentFromText(text, "user")}, true)
}

func declarationTokens(declarations []*genai.FunctionDeclaration) int {
	total := 0
	for _, declaration := range declarations {
		if declaration == nil {
			continue
		}
		data, err := json.Marshal(declaration)
		if err != nil {
			total += estimateTextTokens(declaration.Name + "\n" + declaration.Description)
			continue
		}
		total += estimateTextTokens(string(data))
	}
	return total
}

func toolTokens(tools []tool.Tool) int {
	total := 0
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		if declarer, ok := tool.(interface {
			Declaration() *genai.FunctionDeclaration
		}); ok {
			if declaration := declarer.Declaration(); declaration != nil {
				data, err := json.Marshal(declaration)
				if err == nil {
					total += estimateTextTokens(string(data))
					continue
				}
			}
		}
		total += estimateTextTokens(tool.Name() + "\n" + tool.Description())
	}
	return total
}

func fixedPromptTokens(agentDir, renderedPrompt string, tools []tool.Tool) int {
	total := estimateTextTokens(renderedPrompt)
	if memory, err := ReadMemoryFile(agentDir); err == nil {
		total += estimateTextTokens(memory)
	}
	return total + toolTokens(tools)
}

func fixedPromptTokensForAgent(agentDir string) int {
	if agentDir == "" {
		return 0
	}
	wsDir := FindWorkspaceRootDir(agentDir)
	agentID := filepath.Base(agentDir)
	prompt, err := RenderAgentSystemPrompt(wsDir, agentID)
	if err != nil {
		prompt = ""
	}
	_, declarations, err := BuildFolderAgentTools(agentDir)
	if err != nil {
		declarations = nil
	}
	total := estimateTextTokens(prompt)
	memory, _ := ReadMemoryFile(agentDir)
	return total + estimateTextTokens(memory) + declarationTokens(declarations)
}
