package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestCollaboratorConfirmationExpiryAndBinding(t *testing.T) {
	input := collaboratorInput{Workstream: "team", Actor: "sam"}
	args, _ := json.Marshal(input)
	session := &mcpSession{}
	nonce, err := session.rememberConfirmation(pendingConfirm{tool: "add_collaborator", actor: "pat", args: args, message: "displayed", pinned: collaboratorPin{Workstream: "team", Actor: "sam", Action: "add", Collaborators: []string{"lee"}}})
	if err != nil {
		t.Fatal(err)
	}
	pending := session.pending[nonce]
	if remaining := time.Until(pending.expires); remaining < 9*time.Minute || remaining > 10*time.Minute {
		t.Fatal("confirmation lifetime", remaining)
	}
	if pending.tool != "add_collaborator" || pending.actor != "pat" || pending.message != "displayed" || !bytes.Equal(pending.args, args) || pending.pinned.(collaboratorPin).Collaborators[0] != "lee" {
		t.Fatal("confirmation lost binding")
	}
	pending.expires = time.Now().Add(-time.Second)
	session.pending[nonce] = pending
	if _, ok := session.takeConfirmation(nonce); ok {
		t.Fatal("expired confirmation accepted")
	}
	if _, ok := session.pending[nonce]; ok {
		t.Fatal("expired confirmation not consumed")
	}
}
