package mcpserver

import (
	"context"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// jsonFields lists the JSON names of a tool input struct's fields.
func jsonFields(v any) map[string]bool {
	out := map[string]bool{}
	t := reflect.TypeOf(v)
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		out[name] = true
	}
	return out
}

// The instructions' paging sentence names exactly the tools that page, with
// the parameters they really take; no other tool input has a paging field.
func TestInstructionsPagingMatchesTools(t *testing.T) {
	if strings.Contains(Instructions, "lists take limit and cursor") {
		t.Fatal("instructions still claim every list takes limit and cursor")
	}
	paging := map[string]struct {
		in     any
		fields []string
	}{
		"artex_activity": {artexActivityIn{}, []string{"limit", "before"}},
		"artex_events":   {artexEventsIn{}, []string{"cursor"}},
		"brain_read":     {brainReadIn{}, []string{"offset", "limit_chars"}},
	}
	for tool, p := range paging {
		have := jsonFields(p.in)
		for _, f := range p.fields {
			if !have[f] {
				t.Errorf("%s has no %q parameter", tool, f)
			}
			if !regexp.MustCompile(tool + `[^;.]*\b` + f + `\b`).MatchString(Instructions) {
				t.Errorf("instructions should say %s takes %s", tool, f)
			}
		}
	}
	others := []any{
		emptyIn{}, brainRouteIn{}, brainNextIn{}, brainClaimIn{}, brainToolSchemaIn{}, brainReplyIn{}, brainWaitIn{}, brainReleaseIn{},
		artexTasksIn{}, artexTaskIn{}, artexGraphIn{}, artexNodeIn{}, artexFindingsIn{}, artexTrafficIn{}, artexSQLIn{}, artexTranscriptIn{},
		artexTaskCreateIn{}, artexControlIn{}, artexGoalIn{}, artexChatIn{}, artexFindingIn{}, artexReviewIn{},
	}
	for _, in := range others {
		for _, f := range []string{"limit", "cursor", "before", "offset", "page"} {
			if jsonFields(in)[f] {
				t.Errorf("%T takes %q but the instructions do not list it as paging", in, f)
			}
		}
	}
}

// Wherever a description, prompt or the instructions discuss creating a task,
// they say how to route it to yourself: the brain parameter.
func TestTaskCreationTextsMentionBrain(t *testing.T) {
	s := &Server{}
	texts := map[string]string{
		"instructions":      Instructions,
		"artex_task_create": descArtexTaskCreate, "artex_control": descArtexControl, "artex_goal": descArtexGoal,
		"artex_chat": descArtexChat, "artex_finding": descArtexFinding, "artex_tasks": descArtexTasks, "artex_task": descArtexTask,
		"prompt drive": descPromptDrive, "prompt serve_session": descPromptServeSession,
		"prompt review": descPromptReview, "prompt new_task": descPromptNewTask,
	}
	for name, fn := range map[string]func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error){
		"drive": s.promptDrive, "serve_session": s.promptServeSession, "review": s.promptReview, "new_task": s.promptNewTask,
	} {
		res, err := fn(context.Background(), &mcp.GetPromptRequest{Params: &mcp.GetPromptParams{Arguments: map[string]string{}}})
		if err != nil {
			t.Fatal(err)
		}
		texts["prompt text "+name] = res.Messages[0].Content.(*mcp.TextContent).Text
	}
	creation := regexp.MustCompile(`(?i)artex_task_create|create (a|an ARTEX) task|task creation|creating a task`)
	found := 0
	for name, text := range texts {
		if !creation.MatchString(text) {
			continue
		}
		found++
		if !regexp.MustCompile(`brain[= ]*"?self`).MatchString(text) {
			t.Errorf("%s discusses task creation without the brain parameter", name)
		}
	}
	if found < 3 {
		t.Fatalf("only %d texts discuss task creation; the check matched too little", found)
	}
}
