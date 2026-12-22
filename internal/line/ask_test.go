package line

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"omp-lite/internal/tools"
)

func askWith(input string, req tools.AskRequest) (tools.AskAnswer, string) {
	var out bytes.Buffer
	asker := &consoleAsker{source: newPromptSource(bufio.NewReader(strings.NewReader(input))), out: &out}
	answer, _ := asker.Ask(context.Background(), req)
	return answer, out.String()
}

func TestConsoleAskerSelectsNumberedOption(t *testing.T) {
	req := tools.AskRequest{Question: "Pick", Options: []tools.AskOption{{Label: "alpha"}, {Label: "beta"}}, Recommended: -1}
	answer, shown := askWith("2\n", req)
	if len(answer.Selected) != 1 || answer.Selected[0] != "beta" {
		t.Fatalf("answer = %+v", answer)
	}
	if !strings.Contains(shown, "[question] Pick") || !strings.Contains(shown, "1) alpha") {
		t.Fatalf("prompt output = %q", shown)
	}
}

func TestConsoleAskerDefaultRecommendedAndCancel(t *testing.T) {
	req := tools.AskRequest{Question: "Pick", Options: []tools.AskOption{{Label: "alpha"}, {Label: "beta"}}, Recommended: 1}
	answer, _ := askWith("\n", req)
	if len(answer.Selected) != 1 || answer.Selected[0] != "beta" {
		t.Fatalf("recommended answer = %+v", answer)
	}
	answer, _ = askWith("cancel\n", req)
	if !answer.Canceled {
		t.Fatalf("cancel answer = %+v", answer)
	}
}

func TestConsoleAskerFreeTextAndMulti(t *testing.T) {
	answer, _ := askWith("custom words\n", tools.AskRequest{Question: "Say"})
	if answer.Text != "custom words" {
		t.Fatalf("text answer = %+v", answer)
	}
	multi := tools.AskRequest{Question: "Pick", Multi: true, Options: []tools.AskOption{{Label: "a"}, {Label: "b"}, {Label: "c"}}}
	answer, _ = askWith("1, 3\n", multi)
	if strings.Join(answer.Selected, ",") != "a,c" {
		t.Fatalf("multi answer = %+v", answer)
	}
}
