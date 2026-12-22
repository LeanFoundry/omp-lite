package line

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"omp-lite/internal/tools"
)

// consoleAsker implements tools.Asker for the line interface. Prompts and
// answers drain one promptSource, so exactly one goroutine ever reads stdin
// and a canceled question cannot consume the next prompt.
type consoleAsker struct {
	source *promptSource
	out    io.Writer
}

func (c *consoleAsker) Ask(ctx context.Context, req tools.AskRequest) (tools.AskAnswer, error) {
	fmt.Fprintf(c.out, "\n[question] %s\n", strings.TrimSpace(req.Question))
	for i, option := range req.Options {
		marker := fmt.Sprintf("%d)", i+1)
		if i == req.Recommended {
			marker += " recommended"
		}
		if req.Multi {
			fmt.Fprintf(c.out, "  [ ] %s %s\n", marker, option.Label)
		} else {
			fmt.Fprintf(c.out, "  %s %s\n", marker, option.Label)
		}
	}
	if req.Default != "" {
		fmt.Fprintf(c.out, "  default: %s\n", req.Default)
	}
	if req.Multi {
		fmt.Fprint(c.out, "answer (numbers, comma separated; empty accepts the default/recommended)> ")
	} else {
		fmt.Fprint(c.out, "answer number, text, or 'cancel'> ")
	}

	line, err := c.source.Read(ctx)
	if err != nil && err != context.Canceled && err != context.DeadlineExceeded {
		if line == "" {
			return tools.AskAnswer{Canceled: true}, nil
		}
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return tools.AskAnswer{Canceled: true}, err
	}
	text := strings.TrimSpace(line)
	if strings.EqualFold(text, "cancel") || strings.EqualFold(text, "q") {
		return tools.AskAnswer{Canceled: true}, nil
	}
	if text == "" {
		if req.Default != "" {
			return tools.AskAnswer{Text: req.Default}, nil
		}
		if req.Recommended >= 0 && req.Recommended < len(req.Options) {
			return tools.AskAnswer{Selected: []string{req.Options[req.Recommended].Label}}, nil
		}
		return tools.AskAnswer{Text: ""}, nil
	}
	if len(req.Options) == 0 {
		return tools.AskAnswer{Text: text}, nil
	}
	fields := strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	var selected []string
	for _, field := range fields {
		index, err := strconv.Atoi(field)
		if err != nil || index < 1 || index > len(req.Options) {
			selected = nil
			break
		}
		selected = append(selected, req.Options[index-1].Label)
		if !req.Multi {
			break
		}
	}
	if len(selected) > 0 {
		return tools.AskAnswer{Selected: selected}, nil
	}
	return tools.AskAnswer{Text: text}, nil
}
