package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

var replySchema = json.RawMessage(`{
  "type": "object",
  "required": ["spoken"],
  "properties": {
    "spoken": {"type": "string", "description": "What you say to the user, in your voice. Plain text, no code fences. May be empty if the reply is only artifacts."},
    "artifacts": {
      "type": "array",
      "description": "Things you hand over rather than say: code, drafts, file contents, commands. Each is shown in its own code block after spoken.",
      "items": {
        "type": "object",
        "required": ["body"],
        "properties": {
          "lang": {"type": "string", "description": "Optional language hint, e.g. go, json, sh."},
          "body": {"type": "string"}
        }
      }
    }
  }
}`)

type replyArtifact struct {
	Lang string `json:"lang"`
	Body string `json:"body"`
}

type replyArgs struct {
	Spoken    string          `json:"spoken"`
	Artifacts []replyArtifact `json:"artifacts"`
}

func renderReply(args replyArgs, verbatim []VerbatimBlock, actions []Action, problems []Problem) string {
	var sb strings.Builder
	spoken := strings.TrimSpace(args.Spoken)
	if spoken != "" && !subsumedByVerbatim(spoken, verbatim) {
		sb.WriteString(spoken)
	} else {
		spoken = ""
	}
	for _, a := range args.Artifacts {
		body := strings.TrimRight(a.Body, "\n")
		if body == "" || alreadyShown(body, spoken, verbatim) {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString("```")
		sb.WriteString(strings.TrimSpace(a.Lang))
		sb.WriteByte('\n')
		sb.WriteString(body)
		sb.WriteString("\n```")
	}
	for _, v := range verbatim {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		if strings.Contains(v.Body, "\n") {
			sb.WriteString("```\n")
			sb.WriteString(v.Body)
			sb.WriteString("\n```")
		} else {
			sb.WriteString(v.Body)
		}
	}
	if len(actions) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		for i, a := range actions {
			if i > 0 {
				sb.WriteByte('\n')
			}
			mark := "✅"
			if !a.OK {
				mark = "❌"
			}
			fmt.Fprintf(&sb, "%s %s: %s", mark, a.Tool, a.Result)
		}
	}
	if block := renderProblems(problems); block != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(block)
	}
	return sb.String()
}

func alreadyShown(body, spoken string, verbatim []VerbatimBlock) bool {
	want := normalizeSpoken(body)
	if want == "" {
		return false
	}
	if spoken != "" && strings.Contains(normalizeSpoken(spoken), want) {
		return true
	}
	return subsumedByVerbatim(body, verbatim)
}

func subsumedByVerbatim(spoken string, verbatim []VerbatimBlock) bool {
	want := normalizeSpoken(spoken)
	if want == "" {
		return false
	}
	for _, v := range verbatim {
		if strings.Contains(normalizeSpoken(v.Body), want) {
			return true
		}
	}
	return false
}

func normalizeSpoken(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func renderProblems(problems []Problem) string {
	if len(problems) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, p := range problems {
		if p.Recovered {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("⚠️ I didn't finish this cleanly:")
		}
		sb.WriteString("\n• ")
		sb.WriteString(strings.TrimSpace(p.Detail))
	}
	return sb.String()
}
