package component

import "testing"

func TestSidebarSpinnerAdvancesOnlyWhileActive(t *testing.T) {
	model := NewSidebarModel()
	model.AdvanceSpinner()
	if model.spinnerFrame != 0 {
		t.Fatalf("inactive spinner frame = %d, want 0", model.spinnerFrame)
	}
	model.Active = true
	model.AdvanceSpinner()
	if model.spinnerFrame != 1 {
		t.Fatalf("active spinner frame = %d, want 1", model.spinnerFrame)
	}
}

func TestSidebarTokenPeekCyclesColorsAndFormatsControlCharacters(t *testing.T) {
	model := NewSidebarModel()
	model.SetTokenPeek("first")
	firstColor := model.peekColor
	if model.peekToken != "first" {
		t.Fatalf("peek token = %q, want first", model.peekToken)
	}
	model.SetTokenPeek("\n")
	if model.peekToken != "\\n" {
		t.Fatalf("escaped peek token = %q, want \\n", model.peekToken)
	}
	if model.peekColor == firstColor {
		t.Fatal("new streamed token should use the next peek color")
	}
	model.SetTokenPeek("1234567890123456789")
	if model.peekToken != "123456789012345..." {
		t.Fatalf("long peek token = %q", model.peekToken)
	}
	model.SetSize(10, 20)
	if got := truncateTokenPeek(model.peekToken, model.Width-2); got != "12345..." {
		t.Fatalf("compact peek token = %q", got)
	}
}
