package tools_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const cloudExportsURL = "GET " + grpcHost + "/cloud_export/v202506/exports"

func TestListCloudExports(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{cloudExportsURL: `{"invalidExportsCount":0,"exports":[
		{"id":"1","name":"fine","enabled":true,"cloudProvider":"CLOUD_PROVIDER_AWS","description":"hidden-description",
		 "aws":{"iamRoleArn":"arn:aws:iam::123456789012:role/hidden-role","region":"eu-west-1","bucket":"hidden-bucket","metadataOnly":true,
			"secondaryAwsAccounts":["210987654321"],"secondaryAwsRegions":["us-east-1","eu-west-1"]},
		 "currentStatus":{"status":"OK","errorMessage":"","flowFound":false,"apiAccess":true,"storageAccountAccess":true}},
		{"id":"2","name":"off","enabled":false,"cloudProvider":"CLOUD_PROVIDER_GCE","gce":{"project":"example-project","subscription":"hidden-sub"},
		 "currentStatus":{"status":"ERROR"}},
		{"id":"3","name":"new | export","enabled":true,"cloudProvider":"CLOUD_PROVIDER_OCI",
		 "oci":{"ociUserId":"hidden-user","ociTenancyId":"example-tenancy","ociDefaultRegion":"eu-frankfurt-1"}},
		{"id":"4","name":"broken","enabled":true,"cloudProvider":"CLOUD_PROVIDER_AZURE",
		 "azure":{"subscriptionId":"00000000-0000-0000-0000-000000000000","location":"westeurope","resourceGroup":"hidden-group","storageAccount":"hidden-storage"},
		 "currentStatus":{"status":"ERROR","errorMessage":"no | access\nto https://example.net/logs?sig=hidden-sig","flowFound":true,"apiAccess":true,"storageAccountAccess":false}},
		{"id":"5"}]}`}}
	res := f.call(t, "kentik_list_cloud_exports", nil)
	got := text(t, res)
	if res.IsError {
		t.Fatal(got)
	}
	checkContains(t, got,
		"5 exports: 1 with status OK, 1 with another status or an error, 0 that need checking, 2 with unknown status, 1 disabled",
		"| fine | 1 | aws | 123456789012 + 1 secondary | eu-west-1, us-east-1 | OK | metadata only | yes | yes | - |",
		"| off | 2 | gcp | example-project | ? | disabled, ERROR | ? | ? | ? | - |",
		`| new \| export | 3 | oci | example-tenancy | eu-frankfurt-1 | unknown | ? | ? | ? | - |`,
		`| broken | 4 | azure | 00000000-0000-0000-0000-000000000000 | westeurope | ERROR | yes | yes | no | no \| access to https://example.net/logs?[removed] |`,
		"| ? | 5 | unknown | ? | ? | unknown | ? | ? | ? | - |")
	checkAbsent(t, got, "hidden", "Warning")
	if strings.Index(got, "broken") > strings.Index(got, "fine") || strings.Index(got, "fine") > strings.Index(got, "off") {
		t.Errorf("exports with problems are not first:\n%s", got)
	}

	got = text(t, f.call(t, "kentik_list_cloud_exports", map[string]any{"provider": "GCP"}))
	checkContains(t, got, "1 exports:", "| off |", "1 exports of unknown provider are left out")
	checkAbsent(t, got, "broken", "fine")
}

func TestListCloudExportsEmpty(t *testing.T) {
	aws := `{"exports":[{"id":"1","cloudProvider":"CLOUD_PROVIDER_AWS"}]}`
	for _, tt := range []struct {
		response, provider, want, unwanted string
	}{
		{`{"exports":[],"invalidExportsCount":0}`, "all", "no cloud exports", "Warning"},
		{`{}`, "aws", "no cloud exports", "Warning"},
		{aws, "azure", "None of the 1 cloud exports", "no cloud exports"},
		{`{"exports":[],"invalidExportsCount":2}`, "all", "could not return 2 cloud exports", "no cloud exports"},
	} {
		f := &fakeKentik{responses: map[string]string{cloudExportsURL: tt.response}}
		res := f.call(t, "kentik_list_cloud_exports", map[string]any{"provider": tt.provider})
		if res.IsError {
			t.Errorf("error: %s", text(t, res))
		}
		checkContains(t, text(t, res), tt.want)
		checkAbsent(t, text(t, res), tt.unwanted)
	}
}

func TestListCloudExportsErrors(t *testing.T) {
	for _, provider := range []any{"ibm", 7, true} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_list_cloud_exports", map[string]any{"provider": provider}); !res.IsError || len(f.requests) != 0 {
			t.Errorf("accepted provider %v: %v", provider, f.requests)
		}
	}
	for _, responses := range []map[string]string{
		{}, // not found
		{cloudExportsURL: ""},
		{cloudExportsURL: "not JSON"},
		{cloudExportsURL: `{"exports":{}}`},
	} {
		f := &fakeKentik{responses: responses}
		if res := f.call(t, "kentik_list_cloud_exports", nil); !res.IsError {
			t.Errorf("no error for %v: %s", responses, text(t, res))
		}
		if len(f.requests) != 1 || f.requests[0] != cloudExportsURL || !strings.HasPrefix(f.requests[0], http.MethodGet) {
			t.Errorf("unexpected requests: %v", f.requests)
		}
	}
}

// TestCloudExportHealth checks that exports that may collect nothing do not
// count as OK.
func TestCloudExportHealth(t *testing.T) {
	const ok, check = "1 with status OK", "1 that need checking"
	for _, tt := range []struct{ flags, aws, want string }{
		{`"flowFound":true,"apiAccess":true,"storageAccountAccess":true`, `{}`, ok},
		{``, `{}`, ok}, // not reported
		{`"flowFound":false`, `{}`, check},
		{`"apiAccess":false`, `{}`, check},
		{`"storageAccountAccess":false`, `{}`, check},
		{`"flowFound":false,"apiAccess":true,"storageAccountAccess":false`, `{"metadataOnly":true}`, ok},
		{`"apiAccess":false`, `{"metadataOnly":true}`, check},
	} {
		flags := tt.flags
		if flags != "" {
			flags = "," + flags
		}
		f := &fakeKentik{responses: map[string]string{cloudExportsURL: fmt.Sprintf(
			`{"exports":[{"id":"1","enabled":true,"aws":%s,"currentStatus":{"status":"OK"%s}}]}`, tt.aws, flags)}}
		got := text(t, f.call(t, "kentik_list_cloud_exports", nil))
		checkContains(t, got, tt.want)
		if needsCheck := tt.want == check; strings.Contains(got, "| OK, needs checking |") != needsCheck ||
			strings.Contains(got, "Kentik may not know") != needsCheck {
			t.Errorf("%s, %s: unexpected result:\n%s", tt.flags, tt.aws, got)
		}
	}
}

// TestCloudExportSecrets checks that error messages are shown without
// secrets, but still tell the cause.
func TestCloudExportSecrets(t *testing.T) {
	for _, tt := range []struct {
		message string
		want    string // in the result, or empty for the whole message
	}{
		// Secrets.
		{"password=HIDDEN", "password=[removed]"},
		{"password=abc,HIDDEN;HIDDEN&HIDDEN rejected", "password=[removed] rejected"},
		{`password=abc\"HIDDEN rejected`, "password=[removed] rejected"},
		{"token=HIDDEN password=HIDDEN rejected", "token=[removed] password=[removed] rejected"},
		{"password:HIDDEN rejected", "password:[removed] rejected"},
		{"password: HIDDEN7 rejected", "password: [removed] rejected"},
		{"cannot read secret: password: HIDDEN7", "cannot read secret: password: [removed]"},
		{"token: HIDDENx8fj3 expired", "token: [removed] expired"},
		{"AccountKey=HIDDEN+/==;EndpointSuffix=example.net", "AccountKey=[removed]"},
		{`{"client_secret": "HIDDEN HIDDEN","error":"AccessDenied"}`, `[removed],"error":"AccessDenied"}`},
		{`{"client_secret":"abc\"HIDDEN\",HIDDEN","error":"AccessDenied"}`, `[removed],"error":"AccessDenied"}`},
		{`{"msg":"password=HIDDEN","error":"AccessDenied"}`, `password=[removed]","error":"AccessDenied"}`},
		{`{\"private_key\":\"HIDDEN\",\"error\":\"AccessDenied\"}`, `AccessDenied`},
		{"password='abc\\'HIDDEN HIDDEN' rejected", "password=[removed] rejected"},
		{`secret="HIDDEN cut off`, "secret=[removed]"},
		{"Authorization: Bearer HIDDENHIDDEN", "Authorization: Bearer [removed]"},
		{"Authorization: Basic HIDDEN= rejected", "Authorization: Basic [removed] rejected"},
		{"Authorization: SharedKey acct:HIDDEN== rejected", "Authorization: SharedKey [removed] rejected"},
		{"header SharedKeyLite acct:HIDDEN== rejected", "header SharedKeyLite [removed] rejected"},
		{"sent Bearer HIDDENHIDDEN", "sent Bearer [removed]"},
		{"<Code>Denied</Code><SecretAccessKey>HIDDEN</SecretAccessKey><Key>logs/x</Key>", "<Code>Denied</Code><SecretAccessKey>[removed]</SecretAccessKey><Key>logs/x</Key>"},
		{"AKIAHIDDENHIDDENHIDD is unknown", "[removed] is unknown"},
		{"eyJHIDDEN.HIDDEN.HIDDEN expired", "[removed] expired"},
		{"ya29.a0HIDDEN-HIDDEN_x expired", "[removed] expired"},
		{"get https://user:HIDDEN@example.net/x: timeout", "https://[removed]@example.net/x: timeout"},
		{"get https://user:a@HIDDEN@example.net/x: timeout", "https://[removed]@example.net/x: timeout"},
		{"get https://example.net/x?sv=1&sig=HIDDEN failed", "https://example.net/x?[removed] failed"},
		{"-----BEGIN PRIVATE KEY-----\nHIDDEN\n-----END PRIVATE KEY----- is invalid", "[removed] is invalid"},
		// Cut after redaction, as a part of a secret may not be recognizable.
		{strings.Repeat("x", 280) + " token=HIDDENHIDDEN", "token=[r..."},

		// Causes that must not be lost.
		{"oauth2: cannot fetch token: 400 Bad Request", ""},
		{"cannot fetch token: oauth2: invalid_grant", ""},
		{`cannot fetch token: Post "https://example.net/token": dial tcp: timeout`, ""},
		{"failed to refresh token: AccessDenied: not authorized to perform sts:AssumeRole", ""},
		{"could not decrypt key: AccessDeniedException: no permission", ""},
		{"NoSuchKey: The specified key does not exist", ""},
		{"access denied to KMS key: arn:aws:kms:eu-west-1:123456789012:key/00000000-0000-0000-0000-000000000000", ""},
		{"no access to arn:aws:secretsmanager:eu-west-1:123456789012:secret:example-a1b2c3", ""},
		{"Basic authentication is disabled", ""},
		{"Bearer authorization: not supported", ""},
		{"User arn:aws:iam::123456789012:role/x may not use s3:GetObject (InvalidClientTokenId)", ""},
	} {
		message, err := json.Marshal("Failed: " + tt.message)
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeKentik{responses: map[string]string{cloudExportsURL: fmt.Sprintf(
			`{"exports":[{"id":"1","currentStatus":{"status":"ERROR","errorMessage":%s}}]}`, message)}}
		got := text(t, f.call(t, "kentik_list_cloud_exports", nil))
		want := tt.want
		if want == "" {
			want = "| Failed: " + tt.message + " |"
		}
		checkContains(t, got, want)
		checkAbsent(t, got, "HIDDEN")
	}
}
