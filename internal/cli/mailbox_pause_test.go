package cli

import (
	"fmt"
	"testing"
)

func TestMailboxPauseSurvivesRestartAndResetsPerPair(t *testing.T) {
	home := messageTestHome(t)
	a, b, c := mailboxTestAgent("a", "writer"), mailboxTestAgent("b", "reader"), mailboxTestAgent("c", "tester")
	a.OwnerMS, b.OwnerMS = 5000, 100
	mailboxTestSync(t, home, a, b, c)
	const pause = "paused after 20 messages without the owner; tell the owner and wait for his answer"
	// Each invocation reopens the store. Two independent threads and both
	// directions share one budget, but a third agent has its own.
	inMailboxPane(t, "a")
	first := mailboxTestMessage(t, messageOK(t, home, "send", "reader", "begin", "--json"))
	for range 18 {
		messageOK(t, home, "send", "reader", "next", "--fyi")
	}
	inMailboxPane(t, "b")
	id := fmt.Sprint(first.ID)
	messageOK(t, home, "reply", id, "twentieth", "--urgent")
	messageRefused(t, home, pause, "reply", id, "one too many")
	inMailboxPane(t, "a")
	for range 20 {
		messageOK(t, home, "send", "tester", "other pair")
	}
	mailboxTestSync(t, home, a, c)
	messageRefused(t, home, pause, "send", "reader", "while closed")
	b.Name, b.Session, b.OwnerMS = "editor", "new", 0
	mailboxTestSync(t, home, a, b, c)
	b.OwnerMS = 100
	mailboxTestSync(t, home, a, b, c)
	messageRefused(t, home, pause, "send", "editor", "old owner timestamp")
	b.OwnerMS++
	mailboxTestSync(t, home, a, b, c)
	for range 20 {
		messageOK(t, home, "send", "editor", "after reader input")
	}
	messageRefused(t, home, pause, "send", "reader", "alias")
	messageRefused(t, home, pause, "send", "tester", "unrelated owner input")
	a.OwnerMS++
	mailboxTestSync(t, home, a, b, c)
	messageOK(t, home, "send", "editor", "after writer input")
	messageOK(t, home, "send", "tester", "after writer input")
	for range 21 {
		messageOK(t, home, "send", "deimos", "seat mail")
	}
}
