package backups

import "testing"

// Regression for #218: newS3 gave every S3 request a 30 minute total timeout,
// which fails any transfer that runs longer than that however steadily it
// moves data. A unit test cannot wait 30 minutes for that to trigger, so this
// checks the cause: the client must carry no total timeout. The behaviour
// around stalls is covered by the tests in s3_stall_test.go.
func TestS3ClientHasNoTotalRequestTimeout(t *testing.T) {
	client := newS3(S3Config{
		Endpoint: "https://s3.example.test", Region: "test", Bucket: "backups",
		AccessKey: "access", SecretKey: "secret",
	})
	if client.http.Timeout != 0 {
		t.Fatalf("newS3 sets a total request timeout of %s, which fails any transfer that runs longer than that however steadily it moves data", client.http.Timeout)
	}
}
