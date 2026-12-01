package parser

import (
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"
)

func TestAttachmentLivesOnTheStreamOfEveryEntryPoint(t *testing.T) {
	t.Parallel()
	root, err := Parse("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	query, err := ParseView("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	expression, err := ParseExpression("1 + 1")
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]antlr.Token{
		"Parse": root.GetStart(), "ParseView": query.GetStart(), "ParseExpression": expression.GetStart(),
	} {
		stream := tok.GetInputStream()
		if got := Attachment(stream); got != nil {
			t.Errorf("%s: a new tree holds %v", name, got)
		}
		if got := Attach(stream, name); got != name {
			t.Errorf("%s: Attach returned %v", name, got)
		}
		// The first value stays; a later one does not replace it, and Attach says which won.
		if got := Attach(stream, "other"); got != name {
			t.Errorf("%s: a second Attach returned %v, want the first", name, got)
		}
		if got := Attachment(stream); got != name {
			t.Errorf("%s: Attachment is %v", name, got)
		}
	}
}

// Two trees of one text are two streams: nothing leaks between them.
func TestAttachmentBelongsToOneTree(t *testing.T) {
	t.Parallel()
	a, _ := Parse("SELECT 1")
	b, _ := Parse("SELECT 1")
	Attach(a.GetStart().GetInputStream(), "a")
	if got := Attachment(b.GetStart().GetInputStream()); got != nil {
		t.Errorf("the other tree holds %v", got)
	}
}

// A stream that is not a parse tree's takes nothing.
func TestAttachmentRefusesAForeignStream(t *testing.T) {
	t.Parallel()
	in := antlr.NewInputStream("SELECT 1")
	if got := Attach(in, "x"); got != nil {
		t.Errorf("Attach stored %v on a foreign stream", got)
	}
	if got := Attachment(in); got != nil {
		t.Errorf("Attachment read %v from a foreign stream", got)
	}
}

// Racing attachers agree on one winner, which every reader then sees.
func TestAttachmentHasOneWinnerUnderRace(t *testing.T) {
	t.Parallel()
	root, _ := Parse("SELECT 1")
	stream := root.GetStart().GetInputStream()
	const workers = 16
	got := make([]any, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() { got[i] = Attach(stream, i) })
	}
	wg.Wait()
	for i, g := range got {
		if g != got[0] {
			t.Errorf("attacher %d saw %v, attacher 0 saw %v", i, g, got[0])
		}
	}
	if Attachment(stream) != got[0] {
		t.Errorf("Attachment %v differs from the winner %v", Attachment(stream), got[0])
	}
}
