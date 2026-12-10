package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/bitrise-io/go-steputils/stepconf"
	"github.com/bitrise-io/go-steputils/tools"
	"github.com/bitrise-io/go-utils/v2/errorutil"
	"github.com/bitrise-io/go-utils/v2/log"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const changesNotSentForReviewMessage = "Changes cannot be sent for review automatically. Please set the query parameter changesNotSentForReview to true"
const internalServerError = "googleapi: Error 500"

const changesNotSentForReviewHint = "Google Play does not send this app's changes for review automatically, so nothing was committed. " +
	"Set retry_without_sending_to_review to true to commit without sending for review, then send the changes for review from the Google Play Console."

// changesInReviewFail and changesInReviewUploadBuildOnly are the changes_in_review_behavior values that leave a review
// in progress untouched. The default, cancel_and_resubmit, is Google Play's default too, so the Step does not send it.
const (
	changesInReviewFail            = "fail"
	changesInReviewUploadBuildOnly = "upload_build_only"
)

// changesAlreadyInReviewReason is the error reason Google Play returns to a commit sent with
// changesInReviewBehavior=ERROR_IF_IN_REVIEW while an earlier submission of the app is in review.
const changesAlreadyInReviewReason = "CHANGES_ALREADY_IN_REVIEW"

const errorInfoType = "type.googleapis.com/google.rpc.ErrorInfo"

const changesAlreadyInReviewHint = "Google Play is still reviewing an earlier submission of this app, so nothing was committed and the review continues. " +
	"Run the Step again after the review is complete, or cancel the review in the Google Play Console. " +
	"To cancel the review and submit the new changes instead, set 'Behavior when a review is in progress' (changes_in_review_behavior) to cancel_and_resubmit; " +
	"to upload only the build instead, set it to upload_build_only."

// Google Play does not document whether a build can be committed without a release while a review is in progress. That
// commit is sent with ERROR_IF_IN_REVIEW too, so a refusal leaves the review untouched.
const buildOnlyRefusedHint = "Google Play is still reviewing an earlier submission of this app and refused the upload of only the build, so nothing was committed and the review continues. " +
	"Run the Step again after the review is complete, or cancel the review in the Google Play Console."

// targetSDKTooLowError is Google Play's refusal of an artifact that targets an API level below its current minimum.
// The number Google Play appends is the artifact's version code, not an API level.
const targetSDKTooLowError = "Target SDK of artifact is too low"
const targetSDKTooLowHint = "Google Play requires a higher target API level than the uploaded app targets. The number in the error is the app's version code, not an API level. " +
	"Raise targetSdkVersion in your app's build configuration and build the app again. See https://developer.android.com/google/play/requirements/target-sdk"

const internalServerErrorHint = "Google Play API responded with an unknown error\n" +
	"Suggestion: create a release manually in Google Play Console because the UI has the capability to present the underlying error in certain cases"

// Publisher handles publishing to Google Play with integrated logging
type Publisher struct {
	logger log.Logger
}

// NewPublisher creates a new Publisher instance with the given logger
func NewPublisher(logger log.Logger) *Publisher {
	return &Publisher{logger: logger}
}

// fail logs the error with its causes on separate lines, followed by the hint for it if there is one, and exits.
func (p *Publisher) fail(err error) {
	p.logger.Errorf("%s", errorutil.FormattedError(err))
	if h := hint(err); h != "" {
		p.logger.Warnf("%s", h)
	}
	os.Exit(1)
}

// hint returns what to do about an error with a known fix, or an empty string.
func hint(err error) string {
	var hinted hintedError
	switch {
	case errors.As(err, &hinted):
		return hinted.hint
	case strings.Contains(err.Error(), bundleInstallationWarning):
		return bundleInstallationWarningHint
	case strings.Contains(err.Error(), targetSDKTooLowError):
		return targetSDKTooLowHint
	case strings.Contains(err.Error(), internalServerError):
		return internalServerErrorHint
	}
	return ""
}

// uploadApplications uploads every application file (apk or aab) to the Google Play. Returns the version codes of
// the uploaded apps.
func (p *Publisher) uploadApplications(configs Configs, service *androidpublisher.Service, appEdit *androidpublisher.AppEdit) (map[int64]int, error) {
	appPaths, _ := configs.appPaths()
	mappingPaths := configs.mappingPaths()
	versionCodes := make(map[int64]int)

	var versionCodeListLog bytes.Buffer
	versionCodeListLog.WriteString("New version codes to upload: ")

	expansionFilePaths, err := configs.expansionFiles(appPaths)
	if err != nil {
		return nil, err
	}

	for appIndex, appPath := range appPaths {
		p.logger.Printf("Uploading %v %d/%d", appPath, appIndex+1, len(appPaths))
		versionCode := int64(0)
		appFile, err := os.Open(appPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open app (%s): %w", appPath, err)
		}

		if strings.ToLower(filepath.Ext(appPath)) == ".aab" {
			bundle, err := p.uploadAppBundle(service, configs.PackageName, appEdit.Id, appFile, configs.AckBundleInstallationWarning)
			if err != nil {
				return nil, err
			}
			versionCode = bundle.VersionCode
		} else {
			apk, err := p.uploadAppApk(service, configs.PackageName, appEdit.Id, appFile)
			if err != nil {
				return nil, err
			}
			versionCode = apk.VersionCode

			if len(expansionFilePaths) > 0 {
				if err := p.uploadExpansionFiles(service, expansionFilePaths[appIndex], configs.PackageName, appEdit.Id, versionCode); err != nil {
					return nil, err
				}
			}
		}

		// Upload mapping.txt files
		if len(mappingPaths)-1 >= appIndex && versionCode != 0 {
			filePath := mappingPaths[appIndex]
			if err := p.uploadMappingFile(service, appEdit.Id, versionCode, configs.PackageName, filePath); err != nil {
				return nil, err
			}
			if appIndex < len(appPaths)-1 {
				fmt.Println()
			}
		}

		versionCodes[versionCode]++
		fmt.Fprintf(&versionCodeListLog, "%d", versionCode)
		if appIndex < len(appPaths)-1 {
			versionCodeListLog.WriteString(", ")
		}
	}
	p.logger.Printf("Done uploading of %v apps", len(appPaths))
	p.logger.Printf(versionCodeListLog.String())
	return versionCodes, nil
}

// updateTracks puts the release on the configured track. When Google Play refuses it, the tracks it knows are listed,
// as a track name that does not exist is the most common cause.
func (p *Publisher) updateTracks(configs Configs, service *androidpublisher.Service, appEdit *androidpublisher.AppEdit, release *androidpublisher.TrackRelease) error {
	editsTracksService := androidpublisher.NewEditsTracksService(service)

	// Note we get error if we creating multiple instances of a release with the Completed status.
	// Example: "error: googleapi: Error 400: Too many completed releases specified., releasesTooManyCompletedReleases".
	// Also receiving error when deploying a Completed release when a rollout is in progress:
	// error: googleapi: Error 403: You cannot rollout this release because it does not allow any existing users to upgrade
	// to the newly added APKs., ReleaseValidationErrorKeyApkNoUpgradePaths

	// inProgress preserves complete release even if not specified in releases array.
	// In case only a completed release specified, it halts inProgress releases.

	p.logger.Infof("%s track will be updated.", configs.Track)
	editsTracksUpdateCall := editsTracksService.Update(configs.PackageName, appEdit.Id, configs.Track, &androidpublisher.Track{
		Track:    configs.Track,
		Releases: []*androidpublisher.TrackRelease{release},
	})
	track, err := editsTracksUpdateCall.Do()
	if err != nil {
		fmt.Println()
		p.logger.Infof("Available tracks on Google Play:")
		p.listTracks(configs, service, appEdit)
		p.logger.Println()

		return fmt.Errorf("update call failed: %w", googleError(err))
	}

	p.logger.Printf(" updated track: %s", track.Track)
	return nil
}

// listTracks lists the available tracks for an app
func (p *Publisher) listTracks(configs Configs, service *androidpublisher.Service, appEdit *androidpublisher.AppEdit) {
	editsTracksService := androidpublisher.NewEditsTracksService(service)
	listTracksCall := editsTracksService.List(configs.PackageName, appEdit.Id)

	tracks, err := listTracksCall.Do()
	if err != nil {
		p.logger.Warnf("Unable to fetch track list: %s", err)
		return
	}

	for _, track := range tracks.Tracks {
		p.logger.Printf("- %s", track.Track)
	}
}

func (p *Publisher) versionCodeMapToSlice(codeMap map[int64]int) []int64 {
	var versionCodes []int64
	for code, numArtifacts := range codeMap {
		if numArtifacts > 1 {
			p.logger.Warnf("There were %d artifacts uploaded for version code %d. Duplicate version codes could cause unexpected results.", numArtifacts, code)
		}
		versionCodes = append(versionCodes, code)
	}

	return versionCodes
}

func main() {
	// Initialize logger and publisher
	logger := log.NewLogger()
	publisher := NewPublisher(logger)

	// Getting configs
	fmt.Println()
	logger.Infof("Getting configuration")
	var configs Configs
	if err := stepconf.Parse(&configs); err != nil {
		publisher.fail(fmt.Errorf("couldn't create config: %w", err))
	}
	stepconf.Print(configs)
	logger = log.NewLogger(log.WithDebugLog(configs.IsDebugLog))
	publisher = NewPublisher(logger)
	configs.Logger = logger
	if err := configs.validate(); err != nil {
		publisher.fail(err)
	}
	logger.Donef("Configuration read successfully")

	//
	// Create client and service
	fmt.Println()
	logger.Infof("Authenticating")
	client, err := publisher.createHTTPClient(string(configs.JSONKeyPath))
	if err != nil {
		publisher.fail(fmt.Errorf("failed to create HTTP client: %w", err))
	}
	service, err := androidpublisher.NewService(context.TODO(), option.WithHTTPClient(client))
	if err != nil {
		publisher.fail(fmt.Errorf("failed to create publisher service: %w", err))
	}
	logger.Donef("Authenticated client created")

	//
	// Deploy
	err = publisher.executeEdit(service, configs)

	//
	// Export outputs
	if reason := failureReason(err); reason != "" {
		fmt.Println()
		logger.Infof("Export outputs")
		if exportErr := tools.ExportEnvironmentWithEnvman("FAILURE_REASON", reason); exportErr != nil {
			logger.Warnf("Unable to export failure reason")
		} else {
			logger.Donef("Failure reason exported")
		}
	}

	//
	// Report the result
	if err != nil {
		publisher.fail(err)
	}
}

// executeEdit runs one edit: create, upload, update the track, then validate (dry run) or commit.
func (p *Publisher) executeEdit(service *androidpublisher.Service, configs Configs) error {
	editsService := androidpublisher.NewEditsService(service)

	appEdit, err := p.createEdit(editsService, configs)
	if err != nil {
		return err
	}

	versionCodes, err := p.uploadArtifacts(configs, service, appEdit)
	if err != nil {
		return uploadError{err: err}
	}

	if strings.TrimSpace(configs.Track) == "" {
		p.logger.Infof("Skipping track update")
	} else if err := p.updateTrack(configs, service, appEdit, p.versionCodeMapToSlice(versionCodes)); err != nil {
		return fmt.Errorf("failed to update track: %w", err)
	}

	if configs.DryRun {
		return p.validateEdit(editsService, configs, appEdit)
	}
	return p.commitWithRetries(editsService, service, configs, appEdit)
}

func (p *Publisher) createEdit(editsService *androidpublisher.EditsService, configs Configs) (*androidpublisher.AppEdit, error) {
	fmt.Println()
	p.logger.Infof("Create new edit")
	appEdit, err := editsService.Insert(configs.PackageName, &androidpublisher.AppEdit{}).Do()
	if err != nil {
		return nil, fmt.Errorf("failed to perform edit insert call: %w", googleError(err))
	}
	p.logger.Printf(" editID: %s", appEdit.Id)
	p.logger.Donef("Edit insert created")
	return appEdit, nil
}

func (p *Publisher) uploadArtifacts(configs Configs, service *androidpublisher.Service, appEdit *androidpublisher.AppEdit) (map[int64]int, error) {
	fmt.Println()
	p.logger.Infof("Upload apks or app bundles")
	versionCodes, err := p.uploadApplications(configs, service, appEdit)
	if err != nil {
		return nil, err
	}
	p.logger.Donef("Applications uploaded")
	return versionCodes, nil
}

func (p *Publisher) updateTrack(configs Configs, service *androidpublisher.Service, appEdit *androidpublisher.AppEdit, versionCodes []int64) error {
	fmt.Println()
	p.logger.Infof("Update track")
	release, err := p.createTrackRelease(configs, versionCodes)
	if err != nil {
		return err
	}
	if err := p.updateTracks(configs, service, appEdit, release); err != nil {
		return err
	}
	p.logger.Donef("Track updated")
	return nil
}

func (p *Publisher) validateEdit(editsService *androidpublisher.EditsService, configs Configs, appEdit *androidpublisher.AppEdit) error {
	fmt.Println()
	p.logger.Infof("Dry run: validating edit without committing")
	if _, err := editsService.Validate(configs.PackageName, appEdit.Id).Do(); err != nil {
		return fmt.Errorf("failed to validate edit: %w", googleError(err))
	}
	p.logger.Donef("Edit validated")
	return nil
}

// commitWithRetries commits the edit, once more without sending for review if needed (commitOrRetryWithoutReview); a
// refused commit leaves the edit valid. A commit refused because an earlier submission is in review returns the error with what to do about it
// (changes_in_review_behavior: fail), or is followed by an upload of only the build (upload_build_only).
func (p *Publisher) commitWithRetries(editsService *androidpublisher.EditsService, service *androidpublisher.Service, configs Configs, appEdit *androidpublisher.AppEdit) error {
	switch configs.ChangesInReviewBehavior {
	case changesInReviewFail:
		fmt.Println()
		p.logger.Printf("A review in progress is not cancelled: the commit fails if Google Play is still reviewing an earlier submission.")
	case changesInReviewUploadBuildOnly:
		fmt.Println()
		p.logger.Printf("A review in progress is not cancelled: only the build is uploaded, without a release, if Google Play is still reviewing an earlier submission.")
	}
	changesNotSentForReview, err := p.commitOrRetryWithoutReview(editsService, configs, appEdit, false)
	if !isChangesAlreadyInReview(err) {
		return err
	}
	if configs.ChangesInReviewBehavior != changesInReviewUploadBuildOnly {
		return hintedError{err: err, hint: changesAlreadyInReviewHint}
	}
	return p.commitBuildOnly(editsService, service, configs, changesNotSentForReview, err)
}

// commitOrRetryWithoutReview commits the edit. If Google Play cannot send the changes for review automatically, it
// commits the same edit once more without sending for review (retry_without_sending_to_review), or returns the error
// with what to do about it. It reports whether the last commit was made without sending for review.
func (p *Publisher) commitOrRetryWithoutReview(editsService *androidpublisher.EditsService, configs Configs, appEdit *androidpublisher.AppEdit, changesNotSentForReview bool) (bool, error) {
	err := p.commitEdit(editsService, configs, appEdit, changesNotSentForReview)
	if changesNotSentForReview || !isChangesNotSentForReviewRequired(err) {
		return changesNotSentForReview, err
	}
	if !configs.RetryWithoutSendingToReview {
		return false, hintedError{err: err, hint: changesNotSentForReviewHint}
	}
	p.logger.Warnf("%s", errorutil.FormattedError(err))
	p.logger.Warnf("Google Play does not send this app's changes for review automatically. Committing again without sending for review; send the changes for review from the Google Play Console once the Step finishes.")
	return true, p.commitEdit(editsService, configs, appEdit, true)
}

// commitBuildOnly uploads the apps once more, in a new edit that does not touch any track, and commits it, after
// inReviewErr refused the commit of the edit with the track update. An edit cannot drop its track update, hence the
// new edit and the second upload; the refused edit was never committed, so its version codes are free. The commit
// still sends ERROR_IF_IN_REVIEW, so this never cancels the review in progress.
func (p *Publisher) commitBuildOnly(editsService *androidpublisher.EditsService, service *androidpublisher.Service, configs Configs, changesNotSentForReview bool, inReviewErr error) error {
	// Without a track the refused edit had only the build already, so a second one would be refused the same way.
	if strings.TrimSpace(configs.Track) == "" {
		return hintedError{err: inReviewErr, hint: buildOnlyRefusedHint}
	}

	p.logger.Warnf("%s", errorutil.FormattedError(inReviewErr))
	p.logger.Warnf("Google Play is still reviewing an earlier submission of this app. Uploading only the build instead, in a new edit that does not change the %s track.", configs.Track)
	appEdit, err := p.createEdit(editsService, configs)
	if err != nil {
		return err
	}
	if _, err := p.uploadArtifacts(configs, service, appEdit); err != nil {
		return uploadError{err: err}
	}

	// Google Play may refuse the first edit as in review before it looks at how the changes are sent for review, so
	// the new edit gets the retry without sending for review too.
	_, err = p.commitOrRetryWithoutReview(editsService, configs, appEdit, changesNotSentForReview)
	if isChangesAlreadyInReview(err) {
		return hintedError{err: err, hint: buildOnlyRefusedHint}
	}
	if err != nil {
		return err
	}
	p.logger.Warnf("Only the build was uploaded because a review is in progress: it is not on the %s track and no release was created. Create the release in the Google Play Console once the review is complete.", configs.Track)
	return nil
}

// leavesReviewUntouched reports whether a commit must fail instead of cancelling a review in progress.
func leavesReviewUntouched(configs Configs) bool {
	return configs.ChangesInReviewBehavior == changesInReviewFail || configs.ChangesInReviewBehavior == changesInReviewUploadBuildOnly
}

func (p *Publisher) commitEdit(editsService *androidpublisher.EditsService, configs Configs, appEdit *androidpublisher.AppEdit, changesNotSentForReview bool) error {
	fmt.Println()
	p.logger.Infof("Committing edit")
	call := editsService.Commit(configs.PackageName, appEdit.Id)
	call.ChangesNotSentForReview(changesNotSentForReview)
	// Also sent on the commit without sending for review: it is not known whether that commit cancels a review in
	// progress, and failing is safer than cancelling it.
	if leavesReviewUntouched(configs) {
		call.ChangesInReviewBehavior("ERROR_IF_IN_REVIEW")
	}
	if _, err := call.Do(); err != nil {
		return fmt.Errorf("failed to commit edit: %w", googleError(err))
	}
	p.logger.Donef("Edit committed")
	return nil
}

// hintedError is an error with what to do about it, for an error whose fix depends on where it happened or on the
// Step's inputs, so hint cannot tell it from the error text alone. It takes the
// place of err in the chain, so errorutil.FormattedError prints err's own text once.
type hintedError struct {
	err  error
	hint string
}

func (e hintedError) Error() string { return e.err.Error() }

func (e hintedError) Unwrap() error { return errors.Unwrap(e.err) }

// uploadError is an error from uploading the apps. The Step exports it as FAILURE_REASON.
type uploadError struct {
	err error
}

func (e uploadError) Error() string { return "failed to upload application(s): " + e.err.Error() }

func (e uploadError) Unwrap() error { return e.err }

// failureReason is the FAILURE_REASON output for a deploy error: the upload error followed by the hint for it if
// there is one, or an empty string if the upload did not fail.
func failureReason(err error) string {
	var uploadErr uploadError
	if !errors.As(err, &uploadErr) {
		return ""
	}
	if h := hint(uploadErr.err); h != "" {
		return uploadErr.err.Error() + "\n" + h
	}
	return uploadErr.err.Error()
}

// apiError is a Google API error as the last cause of an error chain. *googleapi.Error unwraps to an error with the
// same text, which errorutil.FormattedError would print as an empty line.
type apiError struct {
	err *googleapi.Error
}

func (e apiError) Error() string { return e.err.Error() }

// As lets errors.As find the *googleapi.Error.
func (e apiError) As(target any) bool {
	if t, ok := target.(**googleapi.Error); ok {
		*t = e.err
		return true
	}
	return false
}

// googleError ends the error chain at the Google API error, if err is one.
func googleError(err error) error {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiError{err: apiErr}
	}
	return err
}

// googleMessage returns Google Play's own message for an API error, or the whole error otherwise.
func googleMessage(err error) string {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Message != "" {
		return apiErr.Message
	}
	return err.Error()
}

// isChangesAlreadyInReview reports whether Google Play refused the commit because a review is in progress, by the
// reason in the error's ErrorInfo details. The details are read as the client parsed them: gax-go's apierror rejects
// Google Play's error body, which also has the legacy errors array.
func isChangesAlreadyInReview(err error) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != http.StatusBadRequest {
		return false
	}
	for _, detail := range apiErr.Details {
		info, ok := detail.(map[string]any)
		if ok && info["@type"] == errorInfoType && info["reason"] == changesAlreadyInReviewReason {
			return true
		}
	}
	return false
}

// isChangesNotSentForReviewRequired reports whether the commit needs changesNotSentForReview=true (after a rejection).
func isChangesNotSentForReviewRequired(err error) bool {
	return err != nil && strings.Contains(googleMessage(err), changesNotSentForReviewMessage)
}
