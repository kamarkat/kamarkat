package lakehouse

import (
	"errors"
	"strings"
	"testing"
)

func TestRedactSecretsAcrossMessagesErrorsStatusAndConditions(t *testing.T) {
	secrets := []string{"s3-super-secret-key", "bearer-tok-9999"}

	rawLog := "connect postgres://lakekeeper:pgpass123@db.internal:5432/lk token=bearer-tok-9999 key=s3-super-secret-key literal=s3-super-secret-key"
	gotLog := RedactSecrets(rawLog, secrets...)
	for _, leak := range []string{"pgpass123", "bearer-tok-9999", "s3-super-secret-key"} {
		if strings.Contains(gotLog, leak) {
			t.Fatalf("RedactSecrets leaked %q in %q", leak, gotLog)
		}
	}

	rawErr := errors.New("POST https://user:pw99@lk.internal failed secret_access_key=s3-super-secret-key")
	gotErr := RedactErr(rawErr, secrets...)
	if gotErr == nil || strings.Contains(gotErr.Error(), "pw99") || strings.Contains(gotErr.Error(), "s3-super-secret-key") {
		t.Fatalf("RedactErr leaked credential: %v", gotErr)
	}

	gotSlice := RedactStrings([]string{"bearer-tok-9999 failed", "clean"}, secrets...)
	if strings.Contains(gotSlice[0], "bearer-tok-9999") || gotSlice[1] != "clean" {
		t.Fatalf("RedactStrings mismatch: %v", gotSlice)
	}

	conds := RedactConditions([]Condition{{
		Type:    "Ready",
		Status:  "False",
		Reason:  "token=bearer-tok-9999",
		Message: "postgres://u:secretpw@host/db s3-super-secret-key",
	}}, secrets...)
	if strings.Contains(conds[0].Reason, "bearer-tok-9999") ||
		strings.Contains(conds[0].Message, "secretpw") ||
		strings.Contains(conds[0].Message, "s3-super-secret-key") {
		t.Fatalf("RedactConditions leaked secret: %+v", conds)
	}
}
