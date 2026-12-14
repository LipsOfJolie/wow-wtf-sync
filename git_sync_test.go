package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/revlist"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	gitserver "github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/utils/ioutil"
)

type gitProgressRoundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTripper gitProgressRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func TestIsRepositoryTimeout(t *testing.T) {
	if !isRepositoryTimeout(errors.Join(errors.New("remote status failed"), context.DeadlineExceeded)) {
		t.Fatal("expected wrapped deadline to be recognized as a repository timeout")
	}
	if isRepositoryTimeout(errors.New("repository not found")) {
		t.Fatal("non-timeout error was recognized as a repository timeout")
	}
}

func TestGitDownloadProgressRoundTripperReportsBytes(t *testing.T) {
	const payload = "packfile data"
	var updates []GitDownloadProgress
	ctx := withGitDownloadProgress(context.Background(), func(progress GitDownloadProgress) {
		updates = append(updates, progress)
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/example/repository.git/git-upload-pack", nil)
	if err != nil {
		t.Fatal(err)
	}

	roundTripper := gitDownloadProgressRoundTripper{
		base: gitProgressRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Body:          io.NopCloser(strings.NewReader(payload)),
				ContentLength: int64(len(payload)),
				Header:        make(http.Header),
			}, nil
		}),
	}
	response, err := roundTripper.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}

	if len(updates) < 2 {
		t.Fatalf("got %d progress updates, want initial and final updates", len(updates))
	}
	final := updates[len(updates)-1]
	if final.Downloaded != int64(len(payload)) || final.Total != int64(len(payload)) {
		t.Fatalf("final progress = %+v, want downloaded and total of %d", final, len(payload))
	}
}

func TestGitDownloadProgressRoundTripperIgnoresOtherEndpoints(t *testing.T) {
	var updates int
	ctx := withGitDownloadProgress(context.Background(), func(GitDownloadProgress) {
		updates++
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.com/example/repository.git/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}

	roundTripper := gitDownloadProgressRoundTripper{
		base: gitProgressRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Body:          io.NopCloser(strings.NewReader("refs")),
				ContentLength: 4,
				Header:        make(http.Header),
			}, nil
		}),
	}
	response, err := roundTripper.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if updates != 0 {
		t.Fatalf("got %d updates for a non-pack endpoint, want none", updates)
	}
}

func TestClassifyRepoStatus(t *testing.T) {
	tests := []struct {
		name            string
		remoteAhead     bool
		localAhead      bool
		hasLocalChanges bool
		want            string
	}{
		{
			name:        "cloud is newer",
			remoteAhead: true,
			want:        RepoStatusCloudNewer,
		},
		{
			name:       "local branch is newer",
			localAhead: true,
			want:       RepoStatusLocalNewer,
		},
		{
			name:            "local files have uncommitted changes",
			hasLocalChanges: true,
			want:            RepoStatusLocalNewer,
		},
		{
			name:        "both branches have changes",
			remoteAhead: true,
			localAhead:  true,
			want:        RepoStatusConflict,
		},
		{
			name:            "cloud and local files have changes",
			remoteAhead:     true,
			hasLocalChanges: true,
			want:            RepoStatusConflict,
		},
		{
			name: "both are up to date",
			want: RepoStatusSynced,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyRepoStatus(tt.remoteAhead, tt.localAhead, tt.hasLocalChanges)
			if got != tt.want {
				t.Errorf("classifyRepoStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRetryRepositoryStatusRetriesAndReturnsSuccess(t *testing.T) {
	attempts := 0
	var waits []time.Duration
	status, err := retryRepositoryStatus(3, 5*time.Second, func(duration time.Duration) {
		waits = append(waits, duration)
	}, func() (string, error) {
		attempts++
		if attempts < 3 {
			return "", errors.New("offline")
		}
		return RepoStatusSynced, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if status != RepoStatusSynced || attempts != 3 {
		t.Errorf("result = (%q, %d attempts), want (%q, 3 attempts)", status, attempts, RepoStatusSynced)
	}
	if len(waits) != 2 || waits[0] != 5*time.Second || waits[1] != 5*time.Second {
		t.Errorf("retry waits = %v, want two 5-second waits", waits)
	}
}

func TestGitPushRestagesSynchronizedFileInsteadOfRejectingIt(t *testing.T) {
	repoPath := t.TempDir()
	repo, err := git.PlainInit(repoPath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, repo, repoPath, "Account/addon.lua", "initial")
	if err := os.WriteFile(filepath.Join(repoPath, "Account", "addon.lua"), []byte("staged version"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.Add("Account/addon.lua"); err != nil {
		t.Fatal(err)
	}

	err = GitPush(repoPath, "", "test push", []string{"Account/addon.lua"}, false)
	if err == nil || strings.Contains(err.Error(), "staged changes") {
		t.Fatalf("GitPush error = %v, want only an eventual remote error, not staged-change rejection", err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatal(err)
	}
	file, err := tree.File("Account/addon.lua")
	if err != nil {
		t.Fatal(err)
	}
	contents, err := file.Contents()
	if err != nil {
		t.Fatal(err)
	}
	if contents != "staged version" {
		t.Fatalf("committed file = %q, want staged synchronized contents", contents)
	}
}

func TestGitPushDoesNotCommitFilesOnlyPresentInLocalRepository(t *testing.T) {
	repoPath := t.TempDir()
	repo, err := git.PlainInit(repoPath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, repo, repoPath, "Account/current.lua", "previous")
	if err := os.WriteFile(filepath.Join(repoPath, "Presentation.odp"), []byte("staged unrelated file"), 0o600); err != nil {
		t.Fatal(err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.Add("Presentation.odp"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoPath, "Account", "current.lua"), []byte("current selected data"), 0o600); err != nil {
		t.Fatal(err)
	}

	err = GitPush(repoPath, "", "test push", []string{"Account/current.lua"}, false)
	if err == nil {
		t.Fatal("GitPush unexpectedly succeeded without a configured remote")
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.File("Presentation.odp"); err == nil {
		t.Fatal("file present only in local repository was committed")
	}
	file, err := tree.File("Account/current.lua")
	if err != nil {
		t.Fatal(err)
	}
	contents, err := file.Contents()
	if err != nil {
		t.Fatal(err)
	}
	if contents != "current selected data" {
		t.Fatalf("selected file = %q, want current selected data", contents)
	}
	if _, err := os.Stat(filepath.Join(repoPath, "Presentation.odp")); err != nil {
		t.Fatalf("unstaged unrelated file should remain in local repository: %v", err)
	}
}

func TestGitPullForceDiscardsLocalChanges(t *testing.T) {
	parent := t.TempDir()
	remotePath := filepath.Join(parent, "remote")
	localPath := filepath.Join(parent, "local")
	remoteRepo, err := git.PlainInit(remotePath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/base.lua", "base")
	remoteURL := installTestRemote(t, remotePath)
	_, err = git.PlainClone(localPath, false, &git.CloneOptions{URL: remoteURL})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(localPath, "Account", "base.lua"), []byte("local change"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GitPull(localPath, "", true); err != nil {
		t.Fatalf("forced GitPull failed: %v", err)
	}

	if contents, err := os.ReadFile(filepath.Join(localPath, "Account", "base.lua")); err != nil || string(contents) != "base" {
		t.Fatalf("local change was not discarded by forced pull: contents = %q, err = %v", contents, err)
	}
}

func TestIncompleteLocalRepositoryIsPreservedAndRecloned(t *testing.T) {
	parent := t.TempDir()
	localPath := filepath.Join(parent, LocalRepoFolder)
	remotePath := filepath.Join(parent, "remote")
	if _, err := git.PlainInit(localPath, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localPath, "keep.txt"), []byte("preserve me"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteRepo, err := git.PlainInit(remotePath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "remote data")
	remoteURL := "https://github.com/test-owner/incomplete-repository.git"
	installTestHTTPSRemote(t, remoteURL, remotePath)
	remoteHead, err := remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}

	repo, err := preserveAndCloneRepository(localPath, "damaged", remoteURL, nil, []plumbing.ReferenceName{remoteHead.Name()})
	if err != nil {
		t.Fatalf("recreate incomplete repository: %v", err)
	}
	head, err := repo.Head()
	if err != nil || head.Hash() != remoteHead.Hash() {
		t.Fatalf("recreated HEAD = %v, err = %v; want %s", head, err, remoteHead.Hash())
	}
	if _, err := os.Stat(filepath.Join(localPath, "Account", "addon.lua")); err != nil {
		t.Fatalf("cloned file missing from active repository: %v", err)
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), LocalRepoFolder+".damaged.") {
			contents, err := os.ReadFile(filepath.Join(parent, entry.Name(), "keep.txt"))
			if err == nil && string(contents) == "preserve me" {
				return
			}
		}
	}
	t.Fatal("incomplete local repository data was not preserved")
}

func TestGetRepositoryReclonesCacheWithoutHead(t *testing.T) {
	parent := t.TempDir()
	localPath := filepath.Join(parent, LocalRepoFolder)
	remotePath := filepath.Join(parent, "remote")
	repoURL := "https://github.com/test-owner/test-repository.git"
	localRepo, err := git.PlainInit(localPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := localRepo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{repoURL}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localPath, "keep.txt"), []byte("preserve me"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteRepo, err := git.PlainInit(remotePath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "remote data")
	installTestHTTPSRemote(t, repoURL, remotePath)

	repo, err := GetRepository(localPath, repoURL, "")
	if err != nil {
		t.Fatalf("GetRepository failed to recover the cache: %v", err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	remoteHead, err := remoteRepo.Head()
	if err != nil || head.Hash() != remoteHead.Hash() {
		t.Fatalf("recovered HEAD = %v, err = %v; want remote HEAD %v", head, err, remoteHead)
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), LocalRepoFolder+".damaged.") {
			contents, err := os.ReadFile(filepath.Join(parent, entry.Name(), "keep.txt"))
			if err == nil && string(contents) == "preserve me" {
				return
			}
		}
	}
	t.Fatal("incomplete cache data was not preserved")
}

func TestShallowRepositoryLimitsHistoryAndSupportsManualSync(t *testing.T) {
	parent := t.TempDir()
	localPath := filepath.Join(parent, "local")
	remotePath := filepath.Join(parent, "remote")
	repoURL := "https://github.com/test-owner/shallow-repository.git"
	remoteRepo, err := git.PlainInit(remotePath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "version 1")
	firstHead, err := remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	archiveBranch := plumbing.NewBranchReferenceName("archive")
	if err := remoteRepo.Storer.SetReference(plumbing.NewHashReference(archiveBranch, firstHead.Hash())); err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "version 2")
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "version 3")
	installTestHTTPSRemote(t, repoURL, remotePath)

	ctx := context.Background()
	localRepo, err := cloneOrInitializeRepositoryContext(ctx, localPath, repoURL, nil, nil)
	if err != nil {
		t.Fatalf("shallow clone failed: %v", err)
	}
	shallowCommits, err := localRepo.Storer.Shallow()
	if err != nil {
		t.Fatal(err)
	}
	if len(shallowCommits) == 0 {
		t.Fatal("clone did not record a shallow history boundary")
	}
	if _, err := localRepo.CommitObject(firstHead.Hash()); !errors.Is(err, plumbing.ErrObjectNotFound) {
		t.Fatalf("old commit lookup error = %v, want the old commit to be absent", err)
	}
	if _, err := localRepo.Reference(plumbing.NewRemoteReferenceName("origin", archiveBranch.Short()), true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("archive branch lookup error = %v, want the other branch to be absent", err)
	}

	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "version 4")
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/addon.lua", "version 5")
	status, err := CheckRepoStatusContext(ctx, localPath, "")
	if err != nil {
		t.Fatalf("status check failed with shallow history: %v", err)
	}
	if status != RepoStatusConflict {
		t.Fatalf("status = %q, want conservative conflict when remote history is outside the shallow boundary", status)
	}

	if err := GitPullContext(ctx, localPath, "", true); err != nil {
		t.Fatalf("forced shallow Pull failed: %v", err)
	}
	remoteHead, err := remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	localHead, err := localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if localHead.Hash() != remoteHead.Hash() {
		t.Fatalf("local HEAD = %s, want remote HEAD %s", localHead.Hash(), remoteHead.Hash())
	}

	if err := os.WriteFile(filepath.Join(localPath, "Account", "addon.lua"), []byte("version 6"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GitPushContext(ctx, localPath, "", "shallow push", []string{"Account/addon.lua"}, false); err != nil {
		t.Fatalf("push from shallow repository failed: %v", err)
	}
	remoteHead, err = remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	localHead, err = localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if localHead.Hash() != remoteHead.Hash() {
		t.Fatalf("remote HEAD = %s, want pushed local HEAD %s", remoteHead.Hash(), localHead.Hash())
	}
	remoteArchive, err := remoteRepo.Reference(archiveBranch, true)
	if err != nil {
		t.Fatal(err)
	}
	if remoteArchive.Hash() != firstHead.Hash() {
		t.Fatalf("archive branch = %s, want unchanged %s", remoteArchive.Hash(), firstHead.Hash())
	}
}

func TestRepositoryPreservationFallsBackToCopyAndActivePath(t *testing.T) {
	parent := t.TempDir()
	localPath := filepath.Join(parent, LocalRepoFolder)
	if err := os.Mkdir(localPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localPath, "keep.txt"), []byte("preserve me"), 0o600); err != nil {
		t.Fatal(err)
	}

	backupPath, err := preserveLocalRepositoryWithRename(localPath, "damaged", func(string, string) error {
		return os.ErrPermission
	})
	if err != nil {
		t.Fatalf("preservation fallback failed: %v", err)
	}
	if contents, err := os.ReadFile(filepath.Join(backupPath, "keep.txt")); err != nil || string(contents) != "preserve me" {
		t.Fatalf("copied backup contents = %q, err = %v", contents, err)
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("original repository should remain when rename is denied: %v", err)
	}

	activePath, err := allocateRecoveredRepositoryPath(localPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(activePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeActiveRepositoryPath(localPath, activePath); err != nil {
		t.Fatal(err)
	}
	resolvedPath, err := resolveLocalRepositoryPath(localPath)
	if err != nil || resolvedPath != activePath {
		t.Fatalf("resolved active path = %q, err = %v; want %q", resolvedPath, err, activePath)
	}
}

func TestFirstPushInitializesAnEmptyRemote(t *testing.T) {
	parent := t.TempDir()
	localPath := filepath.Join(parent, "local")
	remotePath := filepath.Join(parent, "remote")
	if _, err := git.PlainInit(remotePath, false); err != nil {
		t.Fatal(err)
	}
	remoteURL := installTestRemote(t, remotePath)
	if _, err := cloneOrInitializeRepository(localPath, remoteURL, nil, nil); err != nil {
		t.Fatalf("initialize empty remote for first push: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(localPath, "Account"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localPath, "Account", "addon.lua"), []byte("initial data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GitPush(localPath, "", "initial push", []string{"Account/addon.lua"}, true); err != nil {
		t.Fatalf("first push to empty remote failed: %v", err)
	}

	remoteRepo, err := git.PlainOpen(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	head, err := remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := remoteRepo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatal(err)
	}
	file, err := tree.File("Account/addon.lua")
	if err != nil {
		t.Fatal(err)
	}
	contents, err := file.Contents()
	if err != nil || contents != "initial data" {
		t.Fatalf("first pushed file contents = %q, err = %v", contents, err)
	}
}

func TestGitPushForceUpdatesDivergedRemoteBranch(t *testing.T) {
	parent := t.TempDir()
	remotePath := filepath.Join(parent, "remote")
	localPath := filepath.Join(parent, "local")
	remoteRepo, err := git.PlainInit(remotePath, false)
	if err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, remoteRepo, remotePath, "Account/base.lua", "base")
	remoteURL := installTestRemote(t, remotePath)
	localRepo, err := git.PlainClone(localPath, false, &git.CloneOptions{URL: remoteURL})
	if err != nil {
		t.Fatal(err)
	}

	commitRepositoryFile(t, remoteRepo, remotePath, "Account/remote.lua", "remote")
	commitRepositoryFile(t, localRepo, localPath, "Account/local.lua", "old local")
	if err := os.WriteFile(filepath.Join(localPath, "Account", "local.lua"), []byte("new local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GitPush(localPath, "", "forced test push", []string{"Account/local.lua"}, true); err != nil {
		t.Fatalf("forced GitPush failed: %v", err)
	}

	remoteRepo, err = git.PlainOpen(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	remoteHead, err := remoteRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	localHead, err := localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if remoteHead.Hash() != localHead.Hash() {
		t.Fatalf("remote HEAD = %s, want forced local HEAD %s", remoteHead.Hash(), localHead.Hash())
	}
	if _, err := remoteRepo.CommitObject(remoteHead.Hash()); err != nil {
		t.Fatalf("forced remote commit cannot be read: %v", err)
	}
}

func TestDivergedBranchStatusPreservesBothVersions(t *testing.T) {
	localPath := t.TempDir()
	localRepo, err := git.PlainInit(localPath, false)
	if err != nil {
		t.Fatal(err)
	}
	const savedFile = "Realm/SavedVariables/addon.lua"
	commitRepositoryFile(t, localRepo, localPath, savedFile, "base")
	baseHead, err := localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	worktree, err := localRepo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := worktree.Checkout(&git.CheckoutOptions{Hash: baseHead.Hash()}); err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, localRepo, localPath, savedFile, "remote version")
	remoteHead, err := localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if err := worktree.Checkout(&git.CheckoutOptions{Hash: baseHead.Hash()}); err != nil {
		t.Fatal(err)
	}
	commitRepositoryFile(t, localRepo, localPath, savedFile, "local version")
	localHead, err := localRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	localCommit, err := localRepo.CommitObject(localHead.Hash())
	if err != nil {
		t.Fatal(err)
	}
	remoteCommit, err := localRepo.CommitObject(remoteHead.Hash())
	if err != nil {
		t.Fatal(err)
	}
	localIsAncestor, err := localCommit.IsAncestor(remoteCommit)
	if err != nil {
		t.Fatal(err)
	}
	remoteIsAncestor, err := remoteCommit.IsAncestor(localCommit)
	if err != nil {
		t.Fatal(err)
	}
	if localIsAncestor || remoteIsAncestor {
		t.Fatal("test setup did not create diverged histories")
	}
	if status := classifyRepoStatus(true, true, false); status != RepoStatusConflict {
		t.Fatalf("diverged versions classified as %q, want conflict", status)
	}

	for _, version := range []struct {
		hash    plumbing.Hash
		content string
	}{
		{localHead.Hash(), "local version"},
		{remoteHead.Hash(), "remote version"},
	} {
		commit, err := localRepo.CommitObject(version.hash)
		if err != nil {
			t.Fatalf("diverged commit %s was lost: %v", version.content, err)
		}
		tree, err := commit.Tree()
		if err != nil {
			t.Fatal(err)
		}
		file, err := tree.File(savedFile)
		if err != nil {
			t.Fatal(err)
		}
		content, err := file.Contents()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(content, version.content) {
			t.Errorf("commit %s contains %q, want %q", version.hash.String(), content, version.content)
		}
	}
}

func commitRepositoryFile(t *testing.T, repo *git.Repository, root, relativePath, content string) {
	t.Helper()
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	fullPath := filepath.Join(root, filepath.FromSlash(relativePath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.Add(relativePath); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.Commit("test update", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
}

func installTestRemote(t *testing.T, remotePath string) string {
	t.Helper()
	const protocol = "wow-sync-test"
	const remoteURL = protocol + ":///remote"
	previous, hadPrevious := gitclient.Protocols[protocol]
	gitclient.InstallProtocol(protocol, gitserver.NewServer(testRemoteLoader{path: remotePath}))
	t.Cleanup(func() {
		if hadPrevious {
			gitclient.InstallProtocol(protocol, previous)
		} else {
			gitclient.InstallProtocol(protocol, nil)
		}
	})
	return remoteURL
}

func installTestHTTPSRemote(t *testing.T, remoteURL, remotePath string) {
	t.Helper()
	previous := gitclient.Protocols["https"]
	loader := testRemoteLoader{path: remotePath}
	gitclient.InstallProtocol("https", shallowTestTransport{
		loader:   loader,
		receiver: gitserver.NewServer(loader),
	})
	t.Cleanup(func() {
		gitclient.InstallProtocol("https", previous)
	})
}

type shallowTestTransport struct {
	loader   testRemoteLoader
	receiver transport.Transport
}

func (transport shallowTestTransport) NewUploadPackSession(endpoint *transport.Endpoint, _ transport.AuthMethod) (transport.UploadPackSession, error) {
	storage, err := transport.loader.Load(endpoint)
	if err != nil {
		return nil, err
	}
	return &shallowTestUploadPackSession{storage: storage}, nil
}

func (transport shallowTestTransport) NewReceivePackSession(endpoint *transport.Endpoint, auth transport.AuthMethod) (transport.ReceivePackSession, error) {
	return transport.receiver.NewReceivePackSession(endpoint, auth)
}

type shallowTestUploadPackSession struct {
	storage storer.Storer
}

func (session *shallowTestUploadPackSession) AdvertisedReferences() (*packp.AdvRefs, error) {
	return session.AdvertisedReferencesContext(context.Background())
}

func (session *shallowTestUploadPackSession) AdvertisedReferencesContext(context.Context) (*packp.AdvRefs, error) {
	refs := packp.NewAdvRefs()
	if err := refs.Capabilities.Set(capability.Agent, capability.DefaultAgent()); err != nil {
		return nil, err
	}
	if err := refs.Capabilities.Set(capability.OFSDelta); err != nil {
		return nil, err
	}
	if err := refs.Capabilities.Set(capability.Shallow); err != nil {
		return nil, err
	}

	iter, err := session.storage.IterReferences()
	if err != nil {
		return nil, err
	}
	if err := iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.HashReference {
			refs.References[ref.Name().String()] = ref.Hash()
		}
		return nil
	}); err != nil {
		return nil, err
	}
	head, err := session.storage.Reference(plumbing.HEAD)
	if err != nil {
		return nil, err
	}
	if head.Type() == plumbing.SymbolicReference {
		if err := refs.AddReference(head); err != nil {
			return nil, err
		}
		head, err = storer.ResolveReference(session.storage, head.Target())
		if err != nil {
			return nil, err
		}
	}
	if head.Type() == plumbing.HashReference {
		hash := head.Hash()
		refs.Head = &hash
	}
	if len(refs.References) == 0 {
		return nil, transport.ErrEmptyRemoteRepository
	}
	return refs, nil
}

func (session *shallowTestUploadPackSession) UploadPack(ctx context.Context, request *packp.UploadPackRequest) (*packp.UploadPackResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	haves := append([]plumbing.Hash(nil), request.Haves...)
	var shallows []plumbing.Hash
	if !request.Depth.IsZero() {
		for _, wanted := range request.Wants {
			commit, err := object.GetCommit(session.storage, wanted)
			if err != nil {
				return nil, err
			}
			if len(commit.ParentHashes) > 0 {
				haves = append(haves, commit.ParentHashes...)
				shallows = append(shallows, wanted)
			}
		}
	}
	haveObjects, err := revlist.Objects(session.storage, haves, nil)
	if err != nil {
		return nil, err
	}
	objects, err := revlist.Objects(session.storage, request.Wants, haveObjects)
	if err != nil {
		return nil, err
	}

	reader, writer := io.Pipe()
	encoder := packfile.NewEncoder(writer, session.storage, false)
	go func() {
		_, err := encoder.Encode(objects, 10)
		_ = writer.CloseWithError(err)
	}()
	response := packp.NewUploadPackResponseWithPackfile(request, ioutil.NewContextReadCloser(ctx, reader))
	response.Shallows = shallows
	return response, nil
}

func (*shallowTestUploadPackSession) Close() error {
	return nil
}

type testRemoteLoader struct {
	path string
}

func (loader testRemoteLoader) Load(*transport.Endpoint) (storer.Storer, error) {
	repo, err := git.PlainOpen(loader.path)
	if err != nil {
		return nil, err
	}
	return repo.Storer, nil
}
