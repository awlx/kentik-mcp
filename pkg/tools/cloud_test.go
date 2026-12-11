package tools_test

import (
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
		"5 exports: 1 with status OK, 1 with another status or an error, 2 with unknown status, 1 disabled",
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

func TestCloudExportSecrets(t *testing.T) {
	for _, message := range []string{
		"failed: password=HIDDEN",
		"failed: AccountKey=HIDDEN+/==;EndpointSuffix=example.net",
		`failed: {"client_secret": "HIDDEN HIDDEN"}`,
		`failed: {\"private_key\":\"HIDDEN\"}`,
		"failed: Authorization: Bearer HIDDENHIDDEN",
		"failed: AKIAHIDDENHIDDENHIDD",
		"failed: eyJHIDDEN.HIDDEN.HIDDEN",
		"failed: https://user:HIDDEN@example.net/x",
		"failed: https://example.net/x?sv=1&sig=HIDDEN",
		"failed: -----BEGIN PRIVATE KEY-----\nHIDDEN\n-----END PRIVATE KEY-----",
		// Cut after redaction, as a part of a secret may not be recognizable.
		"failed: " + strings.Repeat("x", 280) + " token=HIDDENHIDDEN",
	} {
		f := &fakeKentik{responses: map[string]string{cloudExportsURL: fmt.Sprintf(
			`{"exports":[{"id":"1","currentStatus":{"status":"ERROR","errorMessage":%q}}]}`, message)}}
		got := text(t, f.call(t, "kentik_list_cloud_exports", nil))
		checkContains(t, got, "failed:")
		checkAbsent(t, got, "HIDDEN")
	}

	// Not secrets.
	const message = "AccessDenied: User arn:aws:iam::123456789012:role/x is not authorized to perform s3:GetObject (InvalidClientTokenId)"
	f := &fakeKentik{responses: map[string]string{cloudExportsURL: `{"exports":[{"id":"1","currentStatus":{"errorMessage":"` + message + `"}}]}`}}
	checkContains(t, text(t, f.call(t, "kentik_list_cloud_exports", nil)), message)
}
