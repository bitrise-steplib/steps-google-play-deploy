package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bitrise-io/go-utils/v2/errorutil"
	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestParseURI(t *testing.T) {

	t.Log("parseURI - file://../../../../../../Downloads/key.json")
	{
		keyPth, isRemote, err := parseURI("file://../../../../../../Downloads/key.json")
		require.NoError(t, err)

		require.Equal(t, "../../../../../../Downloads/key.json", keyPth)
		require.Equal(t, false, isRemote)
	}

	t.Log("parseURI - file://./")
	{
		keyPth, isRemote, err := parseURI("file://./testfolder/key.json")
		require.NoError(t, err)

		require.Equal(t, "./testfolder/key.json", keyPth)
		require.Equal(t, false, isRemote)
	}

	t.Log("parseURI - file:///")
	{
		keyPth, isRemote, err := parseURI("file:///testfolder/key.json")
		require.NoError(t, err)

		require.Equal(t, "/testfolder/key.json", keyPth)
		require.Equal(t, false, isRemote)
	}

	t.Log("parseURI - http://")
	{
		keyPth, isRemote, err := parseURI("http://testdomain.com/testsub/key.json")
		require.NoError(t, err)

		require.Equal(t, "http://testdomain.com/testsub/key.json", keyPth)
		require.Equal(t, true, isRemote)
	}

	t.Log("parseURI - https://")
	{
		keyPth, isRemote, err := parseURI("https://testdomain.com/testsub/key.json")
		require.NoError(t, err)

		require.Equal(t, "https://testdomain.com/testsub/key.json", keyPth)
		require.Equal(t, true, isRemote)
	}

	t.Log("parseURI - ./")
	{
		keyPth, isRemote, err := parseURI("./user/test/key.json")
		require.NoError(t, err)

		require.Equal(t, "./user/test/key.json", keyPth)
		require.Equal(t, false, isRemote)
	}

	t.Log("parseURI - /")
	{
		keyPth, isRemote, err := parseURI("/user/test/key.json")
		require.NoError(t, err)

		require.Equal(t, "/user/test/key.json", keyPth)
		require.Equal(t, false, isRemote)
	}
}

func TestCreateHTTPClientReportsAnInvalidKey(t *testing.T) {
	publisher := NewPublisher(log.NewLogger())

	t.Log("local key file")
	{
		keyPath := filepath.Join(t.TempDir(), "key.json")
		require.NoError(t, os.WriteFile(keyPath, []byte("not a service account key"), 0o600))

		client, err := publisher.createHTTPClient(keyPath)

		require.Error(t, err)
		require.Nil(t, client)
		require.Contains(t, err.Error(), keyPath)
	}

	t.Log("downloaded key file")
	{
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not a service account key"))
		}))
		defer server.Close()

		client, err := publisher.createHTTPClient(server.URL + "/key.json")

		require.Error(t, err, "a key that downloads but does not parse is reported, not swallowed")
		require.Nil(t, client)
		require.Contains(t, err.Error(), "downloaded json key file")
	}
}

func TestListTracksSurvivesAFailedListCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"Internal error encountered.","status":"INTERNAL"}}`))
	}))
	defer server.Close()

	service, err := androidpublisher.NewService(context.Background(), option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication())
	require.NoError(t, err)

	publisher := NewPublisher(log.NewLogger())
	require.NotPanics(t, func() {
		publisher.listTracks(Configs{PackageName: "com.example.app"}, service, &androidpublisher.AppEdit{Id: "edit-1"})
	})
}

// fakePlay serves the subset of the Android Publisher API the deploy flow touches and records what it was sent.
type fakePlay struct {
	server               *httptest.Server
	mu                   sync.Mutex
	commitResponses      []fakeResponse // consumed in order, then commits succeed
	trackUpdateResponses []fakeResponse // consumed in order, then track updates succeed
	validateResponses    []fakeResponse // consumed in order, then validations succeed
	uploadResponses      []fakeResponse // consumed in order, then uploads succeed
	tracksList           *fakeResponse  // when set, the tracks list answers with it
	inserts              int
	uploads              int
	validates            int
	commits              []url.Values
	trackUpdates         []androidpublisher.Track
	uploadEdits          []string // the edit of each upload, track update and commit, in order
	trackUpdateEdits     []string
	commitEdits          []string
}

type fakeResponse struct {
	status int
	body   string
}

const fakeEditsPath = "/androidpublisher/v3/applications/com.example.app/edits"

// commitInReviewBody is Google Play's response to a commit sent with ERROR_IF_IN_REVIEW while a review is in progress,
// as seen on the e2e app (#216). Besides the details it has the legacy errors array, which strict JSON parsers such as
// gax-go's apierror reject.
const commitInReviewBody = `{"error":{"code":400,"message":"You already have changes in review. Cancel this review or wait for it to complete before you try again.",` +
	`"errors":[{"message":"You already have changes in review. Cancel this review or wait for it to complete before you try again.","domain":"global","reason":"failedPrecondition"}],` +
	`"status":"FAILED_PRECONDITION",` +
	`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"CHANGES_ALREADY_IN_REVIEW","domain":"googleapis.com","metadata":{"editId":"edit-1","method":"edits.commit","service":"androidpublisher.googleapis.com"}}]}}`

const (
	editBody                  = `{"id":"edit-1"}`
	cannotBeSentForReviewBody = `{"error":{"code":400,"message":"Changes cannot be sent for review automatically. Please set the query parameter changesNotSentForReview to true.","status":"INVALID_ARGUMENT"}}`
)

var (
	commitInReview     = fakeResponse{status: http.StatusBadRequest, body: commitInReviewBody}
	commitOK           = fakeResponse{status: http.StatusOK, body: editBody}
	commitManualReview = fakeResponse{status: http.StatusBadRequest, body: cannotBeSentForReviewBody}
	serverError        = fakeResponse{status: http.StatusInternalServerError, body: `{"error":{"code":500,"message":"Internal error encountered.","status":"INTERNAL"}}`}
)

func newFakePlay(t *testing.T, commitResponses ...fakeResponse) *fakePlay {
	t.Helper()
	f := &fakePlay{commitResponses: commitResponses}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakePlay) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	// Edits are named edit-1, edit-2, ... in the order they are inserted. A call on an edit is "<edit><call>", where
	// call starts with "/" or ":".
	path, isUpload := strings.CutPrefix(r.URL.Path, "/upload")
	editID, call := "", ""
	if onEdit, ok := strings.CutPrefix(path, fakeEditsPath+"/"); ok {
		if i := strings.IndexAny(onEdit, "/:"); i > 0 {
			editID, call = onEdit[:i], onEdit[i:]
		}
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == fakeEditsPath:
		f.inserts++
		_, _ = fmt.Fprintf(w, `{"id":"edit-%d"}`, f.inserts)
	case r.Method == http.MethodPost && isUpload && editID != "":
		f.uploads++
		f.uploadEdits = append(f.uploadEdits, editID)
		if i := f.uploads - 1; i < len(f.uploadResponses) {
			w.WriteHeader(f.uploadResponses[i].status)
			_, _ = w.Write([]byte(f.uploadResponses[i].body))
			return
		}
		_, _ = w.Write([]byte(`{"versionCode":42}`))
	case r.Method == http.MethodGet && !isUpload && call == "/tracks":
		if f.tracksList != nil {
			w.WriteHeader(f.tracksList.status)
			_, _ = w.Write([]byte(f.tracksList.body))
			return
		}
		_, _ = w.Write([]byte(`{"tracks":[{"track":"internal"},{"track":"production"}]}`))
	case r.Method == http.MethodPut && !isUpload && strings.HasPrefix(call, "/tracks/"):
		f.trackUpdateEdits = append(f.trackUpdateEdits, editID)
		body, _ := io.ReadAll(r.Body)
		var track androidpublisher.Track
		if err := json.Unmarshal(body, &track); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if i := len(f.trackUpdates); i < len(f.trackUpdateResponses) {
			f.trackUpdates = append(f.trackUpdates, track)
			w.WriteHeader(f.trackUpdateResponses[i].status)
			_, _ = w.Write([]byte(f.trackUpdateResponses[i].body))
			return
		}
		f.trackUpdates = append(f.trackUpdates, track)
		_, _ = w.Write(body)
	case r.Method == http.MethodPost && !isUpload && call == ":validate":
		f.validates++
		if i := f.validates - 1; i < len(f.validateResponses) {
			w.WriteHeader(f.validateResponses[i].status)
			_, _ = w.Write([]byte(f.validateResponses[i].body))
			return
		}
		_, _ = w.Write([]byte(editBody))
	case r.Method == http.MethodPost && !isUpload && call == ":commit":
		f.commitEdits = append(f.commitEdits, editID)
		resp := commitOK
		if i := len(f.commits); i < len(f.commitResponses) {
			resp = f.commitResponses[i]
		}
		f.commits = append(f.commits, r.URL.Query())
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unexpected call ` + r.Method + " " + r.URL.Path + `"}}`))
	}
}

func (f *fakePlay) service(t *testing.T) *androidpublisher.Service {
	t.Helper()
	service, err := androidpublisher.NewService(context.Background(), option.WithEndpoint(f.server.URL+"/"), option.WithoutAuthentication())
	require.NoError(t, err)
	return service
}

func testConfigs(t *testing.T) Configs {
	t.Helper()
	apk := filepath.Join(t.TempDir(), "app.apk")
	require.NoError(t, os.WriteFile(apk, []byte("not really an apk"), 0o600))
	return Configs{
		PackageName: "com.example.app",
		AppPath:     apk,
		Track:       "internal",
		Logger:      log.NewLogger(),
	}
}

func TestDeployCommitsOnce(t *testing.T) {
	play := newFakePlay(t)
	configs := testConfigs(t)

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	require.Equal(t, 1, play.inserts)
	require.Equal(t, 1, play.uploads)
	require.Len(t, play.trackUpdates, 1)
	require.Equal(t, releaseStatusCompleted, play.trackUpdates[0].Releases[0].Status)
	require.Equal(t, []int64{42}, []int64(play.trackUpdates[0].Releases[0].VersionCodes))
	require.Len(t, play.commits, 1)
	require.Equal(t, "false", play.commits[0].Get("changesNotSentForReview"))
}

func TestDeployDryRunValidatesInsteadOfCommitting(t *testing.T) {
	play := newFakePlay(t)
	configs := testConfigs(t)
	configs.DryRun = true

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	require.Equal(t, 1, play.validates)
	require.Empty(t, play.commits)
}

func TestDeployRetriesWithoutSendingToReviewOnTheSameEdit(t *testing.T) {
	play := newFakePlay(t, commitManualReview, commitOK)
	configs := testConfigs(t)
	configs.RetryWithoutSendingToReview = true

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	require.Equal(t, 1, play.inserts, "the refused commit leaves the edit valid, it is reused")
	require.Equal(t, 1, play.uploads, "the artifact is not uploaded again")
	require.Len(t, play.trackUpdates, 1)
	require.Len(t, play.commits, 2)
	require.Equal(t, "false", play.commits[0].Get("changesNotSentForReview"))
	require.Equal(t, "true", play.commits[1].Get("changesNotSentForReview"))
}

func TestDeployFailsWithoutRetryWhenChangesCannotBeSentForReview(t *testing.T) {
	play := newFakePlay(t, commitManualReview)
	configs := testConfigs(t)

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to commit edit: ")
	require.ErrorContains(t, err, changesNotSentForReviewMessage)
	require.Equal(t, changesNotSentForReviewHint, hint(err))
	require.Equal(t, "failed to commit edit:\n  googleapi: Error 400: "+changesNotSentForReviewMessage+".", errorutil.FormattedError(err), "the hint does not add a level")
	require.Len(t, play.commits, 1)
}

func TestDeployReportsATrackUpdateFailureEvenWhenTracksCannotBeListed(t *testing.T) {
	play := newFakePlay(t)
	play.trackUpdateResponses = []fakeResponse{{status: http.StatusNotFound, body: `{"error":{"code":404,"message":"Track not found.","status":"NOT_FOUND"}}`}}
	play.tracksList = &serverError
	configs := testConfigs(t)
	configs.Track = "no-such-track"

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to update track")
	require.ErrorContains(t, err, "Track not found")
	require.Empty(t, play.commits)
}

func TestDeployFailsWhenTheCommitWithoutSendingForReviewIsRefusedToo(t *testing.T) {
	play := newFakePlay(t, commitManualReview, commitManualReview)
	configs := testConfigs(t)
	configs.RetryWithoutSendingToReview = true

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to commit edit: ")
	require.ErrorContains(t, err, changesNotSentForReviewMessage)
	require.Empty(t, hint(err), "the retry input is already set")
	require.Len(t, play.commits, 2, "the Step retries once")
}

func TestDeployDryRunFailsWithoutCommittingWhenTheValidationFails(t *testing.T) {
	play := newFakePlay(t)
	play.validateResponses = []fakeResponse{serverError}
	configs := testConfigs(t)
	configs.DryRun = true

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to validate edit")
	require.Equal(t, 1, play.validates)
	require.Empty(t, play.commits)
}

func TestDeployDryRunDoesNotRetryIntoACommitWhenChangesCannotBeSentForReview(t *testing.T) {
	play := newFakePlay(t)
	play.validateResponses = []fakeResponse{commitManualReview}
	configs := testConfigs(t)
	configs.DryRun = true
	configs.RetryWithoutSendingToReview = true

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to validate edit")
	require.ErrorContains(t, err, changesNotSentForReviewMessage)
	require.Empty(t, hint(err), "the retry input does not apply to a dry run")
	require.Equal(t, 1, play.validates)
	require.Empty(t, play.commits, "a dry run never commits, not even without sending for review")
}

func TestDeploySendsChangesInReviewBehaviorOnlyToLeaveAReviewUntouched(t *testing.T) {
	tests := []struct {
		name     string
		behavior string
		want     []string
	}{
		{"default", "", []string{""}},
		{"cancel_and_resubmit", "cancel_and_resubmit", []string{""}},
		{"fail", changesInReviewFail, []string{"ERROR_IF_IN_REVIEW"}},
		{"upload_build_only", changesInReviewUploadBuildOnly, []string{"ERROR_IF_IN_REVIEW"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			play := newFakePlay(t)
			configs := testConfigs(t)
			configs.ChangesInReviewBehavior = tt.behavior

			require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

			var got []string
			for _, commit := range play.commits {
				got = append(got, commit.Get("changesInReviewBehavior"))
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDeployLeavesAReviewInProgressUntouchedWithFail(t *testing.T) {
	play := newFakePlay(t, commitInReview)
	configs := testConfigs(t)
	configs.ChangesInReviewBehavior = changesInReviewFail

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "You already have changes in review.")
	require.Equal(t, changesAlreadyInReviewHint, hint(err))
	// The hint does not add a level. Google Play's ErrorInfo details and legacy reason follow its message, flattened by
	// FormattedError, as in the e2e app's log (#216).
	require.Equal(t, "failed to commit edit:\n"+
		"  googleapi: Error 400: You already have changes in review. Cancel this review or wait for it to complete before you try again.\n"+
		"  Details:\n  [\n  {\n"+
		"  \"@type\": \"type.googleapis.com/google.rpc.ErrorInfo\",\n"+
		"  \"domain\": \"googleapis.com\",\n"+
		"  \"metadata\": {\n  \"editId\": \"edit-1\",\n  \"method\": \"edits.commit\",\n  \"service\": \"androidpublisher.googleapis.com\"\n  },\n"+
		"  \"reason\": \"CHANGES_ALREADY_IN_REVIEW\"\n  }\n  ]\n"+
		"  , failedPrecondition", errorutil.FormattedError(err))
	require.Empty(t, failureReason(err), "only an upload error is a failure reason")
	require.Len(t, play.commits, 1)
}

func TestDeployKeepsChangesInReviewBehaviorOnTheRetryWithoutSendingToReview(t *testing.T) {
	play := newFakePlay(t, commitManualReview, commitInReview)
	configs := testConfigs(t)
	configs.RetryWithoutSendingToReview = true
	configs.ChangesInReviewBehavior = changesInReviewFail

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.Equal(t, changesAlreadyInReviewHint, hint(err))
	require.Len(t, play.commits, 2)
	require.Equal(t, "true", play.commits[1].Get("changesNotSentForReview"))
	require.Equal(t, "ERROR_IF_IN_REVIEW", play.commits[1].Get("changesInReviewBehavior"))
}

func TestDeployUploadsOnlyTheBuildWhenAReviewIsInProgress(t *testing.T) {
	play := newFakePlay(t, commitInReview, commitOK)
	configs := testConfigs(t)
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	// The build is uploaded again in a second edit, which gets no track update.
	require.Equal(t, 2, play.inserts)
	require.Equal(t, []string{"edit-1", "edit-2"}, play.uploadEdits)
	require.Equal(t, []string{"edit-1"}, play.trackUpdateEdits)
	require.Equal(t, []string{"edit-1", "edit-2"}, play.commitEdits)
	require.Equal(t, "ERROR_IF_IN_REVIEW", play.commits[1].Get("changesInReviewBehavior"), "the upload of only the build must not cancel the review either")
	require.Equal(t, "false", play.commits[1].Get("changesNotSentForReview"))
}

func TestDeployFailsWhenTheUploadOfOnlyTheBuildIsRefusedToo(t *testing.T) {
	play := newFakePlay(t, commitInReview, commitInReview)
	configs := testConfigs(t)
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "You already have changes in review.")
	require.Equal(t, buildOnlyRefusedHint, hint(err))
	require.Empty(t, failureReason(err), "only an upload error is a failure reason")
	require.Equal(t, []string{"edit-1", "edit-2"}, play.commitEdits)
}

func TestDeployReportsAFailureReasonWhenTheSecondUploadFails(t *testing.T) {
	uploadOK := fakeResponse{status: http.StatusOK, body: `{"versionCode":42}`}
	play := newFakePlay(t, commitInReview)
	play.uploadResponses = []fakeResponse{uploadOK, serverError}
	configs := testConfigs(t)
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "failed to upload application(s)")
	require.NotEmpty(t, failureReason(err))
	require.Equal(t, []string{"edit-1"}, play.commitEdits, "an edit whose upload failed is not committed")
}

func TestDeployDoesNotFallBackToAnUploadOfOnlyTheBuild(t *testing.T) {
	tests := []struct {
		name     string
		behavior string
		track    string
		response fakeResponse
		wantHint string
	}{
		{"fail", changesInReviewFail, "internal", commitInReview, changesAlreadyInReviewHint},
		{"no track, the refused edit had only the build already", changesInReviewUploadBuildOnly, "", commitInReview, buildOnlyRefusedHint},
		{"another commit error", changesInReviewUploadBuildOnly, "internal", serverError, internalServerErrorHint},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			play := newFakePlay(t, tt.response)
			configs := testConfigs(t)
			configs.ChangesInReviewBehavior = tt.behavior
			configs.Track = tt.track

			err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

			require.Error(t, err)
			require.Equal(t, tt.wantHint, hint(err))
			require.Equal(t, 1, play.inserts)
			require.Equal(t, 1, play.uploads)
			require.Len(t, play.commits, 1)
		})
	}
}

func TestDeployRetriesWithoutSendingToReviewThenUploadsOnlyTheBuild(t *testing.T) {
	play := newFakePlay(t, commitManualReview, commitInReview, commitOK)
	configs := testConfigs(t)
	configs.RetryWithoutSendingToReview = true
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	require.Equal(t, []string{"edit-1", "edit-1", "edit-2"}, play.commitEdits)
	require.Equal(t, []string{"edit-1"}, play.trackUpdateEdits)
	require.Equal(t, "true", play.commits[2].Get("changesNotSentForReview"), "the upload of only the build stays without sending for review")
	require.Equal(t, "ERROR_IF_IN_REVIEW", play.commits[2].Get("changesInReviewBehavior"))
}

func TestDeployRetriesTheUploadOfOnlyTheBuildWithoutSendingToReview(t *testing.T) {
	// Google Play refuses the first edit as in review before it says the changes cannot be sent for review.
	play := newFakePlay(t, commitInReview, commitManualReview, commitOK)
	configs := testConfigs(t)
	configs.RetryWithoutSendingToReview = true
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	require.NoError(t, NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs))

	require.Equal(t, []string{"edit-1", "edit-2", "edit-2"}, play.commitEdits, "the retry reuses the second edit")
	require.Equal(t, []string{"edit-1", "edit-2"}, play.uploadEdits)
	require.Equal(t, "false", play.commits[1].Get("changesNotSentForReview"))
	require.Equal(t, "true", play.commits[2].Get("changesNotSentForReview"))
	require.Equal(t, "ERROR_IF_IN_REVIEW", play.commits[2].Get("changesInReviewBehavior"))
}

func TestDeployFailsWithoutRetryWhenTheUploadOfOnlyTheBuildCannotBeSentForReview(t *testing.T) {
	play := newFakePlay(t, commitInReview, commitManualReview)
	configs := testConfigs(t)
	configs.ChangesInReviewBehavior = changesInReviewUploadBuildOnly

	err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), configs)

	require.ErrorContains(t, err, "Changes cannot be sent for review automatically.")
	require.Equal(t, changesNotSentForReviewHint, hint(err))
	require.Equal(t, []string{"edit-1", "edit-2"}, play.commitEdits)
}

func TestDeployReportsAFailureReasonOnlyWhenTheUploadFails(t *testing.T) {
	versionCodeUsed := fakeResponse{status: http.StatusForbidden, body: `{"error":{"code":403,"message":"Version code 42 has already been used.","status":"PERMISSION_DENIED"}}`}

	tests := []struct {
		name              string
		uploadResponses   []fakeResponse
		commitResponses   []fakeResponse
		wantFailureReason string
	}{
		{"upload succeeds", nil, nil, ""},
		{"upload refused", []fakeResponse{versionCodeUsed}, nil, "Version code 42 has already been used."},
		{"commit refused", nil, []fakeResponse{commitManualReview}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			play := newFakePlay(t, tt.commitResponses...)
			play.uploadResponses = tt.uploadResponses

			err := NewPublisher(log.NewLogger()).executeEdit(play.service(t), testConfigs(t))

			if tt.wantFailureReason == "" {
				require.Empty(t, failureReason(err))
			} else {
				require.Contains(t, failureReason(err), tt.wantFailureReason)
			}
		})
	}
}

func TestHint(t *testing.T) {
	wrappedGoogleError := func(code int, message string) error {
		return fmt.Errorf("failed to upload application(s): %w", &googleapi.Error{Code: code, Message: message})
	}

	require.Empty(t, hint(wrappedGoogleError(400, changesNotSentForReviewMessage)), "only the commit flow knows whether the retry input helps")
	require.Equal(t, "set the input", hint(fmt.Errorf("failed to commit edit: %w", hintedError{err: errors.New("refused"), hint: "set the input"})))
	require.Equal(t, bundleInstallationWarningHint, hint(wrappedGoogleError(403, "The installation of the app bundle may be too large and trigger user warning on some devices, and this needs to be explicitly acknowledged in the request.")))
	require.Equal(t, targetSDKTooLowHint, hint(wrappedGoogleError(403, "Target SDK of artifact is too low: 42")))
	require.Equal(t, internalServerErrorHint, hint(wrappedGoogleError(500, "Internal error encountered.")))
	require.Empty(t, hint(wrappedGoogleError(403, "Version code 42 has already been used.")))
}

func TestFailureReasonIsTheUploadErrorWithItsHint(t *testing.T) {
	cause := fmt.Errorf("failed to upload apk: %w", googleError(&googleapi.Error{Code: 500, Message: "Internal error encountered."}))

	require.Equal(t, cause.Error()+"\n"+internalServerErrorHint, failureReason(uploadError{err: cause}))
	require.Equal(t, "version code used", failureReason(uploadError{err: errors.New("version code used")}))
	require.Empty(t, failureReason(errors.New("failed to commit edit: refused")), "only upload errors are failure reasons")
	require.Empty(t, failureReason(nil))
}

func TestGoogleErrorIsTheLastCause(t *testing.T) {
	inner := &googleapi.Error{Code: 400, Message: "This edit has expired, please create a new Edit."}
	inner.Wrap(errors.New(inner.Error()))
	err := uploadError{err: fmt.Errorf("failed to upload apk: %w", googleError(inner))}

	require.Equal(t, "failed to upload application(s):\n  failed to upload apk:\n    googleapi: Error 400: This edit has expired, please create a new Edit.", errorutil.FormattedError(err))
	var apiErr *googleapi.Error
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 400, apiErr.Code)

	plain := errors.New("connection reset")
	require.Equal(t, plain, googleError(plain))
}
