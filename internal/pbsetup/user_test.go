package pbsetup

import (
	"context"
	"testing"
)

func TestSetupUserUpsertsWithoutPasswordRehash(t *testing.T) {
	app := newTestApp(t)
	opts := userOptions{GatewayUsername: "alice", GatewayPassword: "password"}
	if err := runUser(context.Background(), app, opts); err != nil {
		t.Fatal(err)
	}
	user, err := app.FindFirstRecordByData("users", "username", "alice")
	if err != nil {
		t.Fatal(err)
	}
	id, hash := user.Id, user.GetString("password")
	if err := runUser(context.Background(), app, opts); err != nil {
		t.Fatal(err)
	}
	user, err = app.FindFirstRecordByData("users", "username", "alice")
	if err != nil || user.Id != id || user.GetString("password") != hash || !user.GetBool("enabled") || !user.Verified() {
		t.Fatalf("user changed unexpectedly: %#v", user)
	}
}
