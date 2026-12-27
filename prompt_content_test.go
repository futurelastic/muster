package fleet

import "testing"

// muster #663: a subscriber that was told of a dialog from the screen is told
// again when the runtime's own words for it arrive, though its nonce is the same.
func TestTheWordsArrivingFromTheRuntimeIsAMaterialChange(t *testing.T) {
	screen := SessionState{Status: StatusWaitingInput, Prompt: &SessionPrompt{Options: []string{"Yes", "No"}, Nonce: "n"}}
	filled := *screen.Prompt
	filled.Question, filled.ContentSource = "the whole command", PromptContentHook
	hooked := screen
	hooked.Prompt = &filled
	if !screen.MateriallyDiffers(hooked) || !hooked.MateriallyDiffers(screen) {
		t.Error("the runtime's words arriving was not material")
	}
	again := filled
	same := screen
	same.Prompt = &again
	if hooked.MateriallyDiffers(same) {
		t.Error("the same prompt read twice differs from itself")
	}
}
