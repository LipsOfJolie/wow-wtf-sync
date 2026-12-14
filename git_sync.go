package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const gitNetworkTimeout = 10 * time.Minute
const gitStartupAttempts = 3
const gitStartupRetryInterval = 5 * time.Second
const gitHistoryDepth = 1

func isRepositoryTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

func init() {
	gitclient.InstallProtocol("https", githttp.NewClient(&http.Client{
		Timeout:   gitNetworkTimeout,
		Transport: gitDownloadProgressRoundTripper{base: http.DefaultTransport},
	}))
}

type GitDownloadProgress struct {
	Downloaded     int64
	Total          int64
	BytesPerSecond int64
}

type gitDownloadProgressKey struct{}
type gitUploadProgressKey struct{}

func withGitDownloadProgress(ctx context.Context, report func(GitDownloadProgress)) context.Context {
	return context.WithValue(ctx, gitDownloadProgressKey{}, report)
}

type GitUploadProgress struct {
	Uploaded       int64
	Total          int64
	BytesPerSecond int64
}

func withGitUploadProgress(ctx context.Context, report func(GitUploadProgress)) context.Context {
	return context.WithValue(ctx, gitUploadProgressKey{}, report)
}

type gitDownloadProgressRoundTripper struct {
	base http.RoundTripper
}

func (transport gitDownloadProgressRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost &&
		strings.HasSuffix(strings.TrimRight(request.URL.Path, "/"), "/git-receive-pack") &&
		request.Body != nil {
		if report, ok := request.Context().Value(gitUploadProgressKey{}).(func(GitUploadProgress)); ok {
			request.Body = &gitUploadProgressReadCloser{
				ReadCloser: request.Body,
				total:      request.ContentLength,
				report:     report,
				lastReport: time.Now(),
			}
		}
	}
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if request.Method != http.MethodPost ||
		!strings.HasSuffix(strings.TrimRight(request.URL.Path, "/"), "/git-upload-pack") ||
		response.StatusCode != http.StatusOK ||
		response.Body == nil {
		return response, nil
	}
	report, ok := request.Context().Value(gitDownloadProgressKey{}).(func(GitDownloadProgress))
	if !ok {
		return response, nil
	}

	total := response.ContentLength
	if total < 0 {
		total = 0
	}
	reader := &gitDownloadProgressReadCloser{
		ReadCloser: response.Body,
		total:      total,
		stop:       make(chan struct{}),
		report:     report,
	}
	response.Body = reader
	reader.notify()
	go reader.reportWhileReading()
	return response, nil
}

type gitDownloadProgressReadCloser struct {
	io.ReadCloser
	mu           sync.Mutex
	total        int64
	downloaded   int64
	lastBytes    int64
	lastReported time.Time
	stop         chan struct{}
	stopOnce     sync.Once
	report       func(GitDownloadProgress)
}

func (reader *gitDownloadProgressReadCloser) Read(buffer []byte) (int, error) {
	n, err := reader.ReadCloser.Read(buffer)
	reader.mu.Lock()
	reader.downloaded += int64(n)
	reader.mu.Unlock()
	if err != nil {
		reader.notifyAt(time.Now())
		reader.stopReporting()
	}
	return n, err
}

func (reader *gitDownloadProgressReadCloser) Close() error {
	err := reader.ReadCloser.Close()
	reader.notifyAt(time.Now())
	reader.stopReporting()
	return err
}

func (reader *gitDownloadProgressReadCloser) reportWhileReading() {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-reader.stop:
			return
		case now := <-ticker.C:
			reader.notifyAt(now)
		}
	}
}

func (reader *gitDownloadProgressReadCloser) stopReporting() {
	reader.stopOnce.Do(func() {
		close(reader.stop)
	})
}

func (reader *gitDownloadProgressReadCloser) notify() {
	reader.notifyAt(time.Now())
}

func (reader *gitDownloadProgressReadCloser) notifyAt(now time.Time) {
	reader.mu.Lock()
	elapsed := now.Sub(reader.lastReported).Seconds()
	var speed int64
	if elapsed > 0 {
		speed = int64(float64(reader.downloaded-reader.lastBytes) / elapsed)
	}
	progress := GitDownloadProgress{
		Downloaded:     reader.downloaded,
		Total:          reader.total,
		BytesPerSecond: speed,
	}
	reader.lastBytes = reader.downloaded
	reader.lastReported = now
	reader.mu.Unlock()
	reader.report(progress)
}

type gitUploadProgressReadCloser struct {
	io.ReadCloser
	mu         sync.Mutex
	total      int64
	uploaded   int64
	lastBytes  int64
	lastReport time.Time
	report     func(GitUploadProgress)
}

func (reader *gitUploadProgressReadCloser) Read(buffer []byte) (int, error) {
	n, err := reader.ReadCloser.Read(buffer)
	reader.mu.Lock()
	reader.uploaded += int64(n)
	now := time.Now()
	shouldReport := now.Sub(reader.lastReport) >= 300*time.Millisecond || err != nil
	if shouldReport {
		elapsed := now.Sub(reader.lastReport).Seconds()
		var speed int64
		if elapsed > 0 {
			speed = int64(float64(reader.uploaded-reader.lastBytes) / elapsed)
		}
		progress := GitUploadProgress{
			Uploaded:       reader.uploaded,
			Total:          reader.total,
			BytesPerSecond: speed,
		}
		reader.lastBytes = reader.uploaded
		reader.lastReport = now
		reader.mu.Unlock()
		reader.report(progress)
		return n, err
	}
	reader.mu.Unlock()
	return n, err
}

func (reader *gitUploadProgressReadCloser) Close() error {
	err := reader.ReadCloser.Close()
	reader.mu.Lock()
	progress := GitUploadProgress{
		Uploaded: reader.uploaded,
		Total:    reader.total,
	}
	reader.mu.Unlock()
	reader.report(progress)
	return err
}

const (
	RepoStatusCloudNewer = "cloud_newer"
	RepoStatusLocalNewer = "local_newer"
	RepoStatusConflict   = "conflict"
	RepoStatusSynced     = "synced"
)

func CheckRepositoryAccess(repoURL, token string) error {
	return CheckRepositoryAccessContext(context.Background(), repoURL, token)
}

func CheckRepositoryAccessContext(ctx context.Context, repoURL, token string) error {
	if token == "" {
		return errors.New("GitHub token is empty")
	}
	apiURL, err := repositoryAccessAPIURL(repoURL)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+token)
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("check GitHub repository access: %w", err)
	}
	closeErr := resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.Join(fmt.Errorf("GitHub repository access check returned HTTP %d", resp.StatusCode), closeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close GitHub repository access response: %w", closeErr)
	}
	return nil
}

func repositoryAccessAPIURL(repoURL string) (string, error) {
	cleanURL, err := validateGitHubRepoURL(repoURL)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(cleanURL)
	if err != nil {
		return "", fmt.Errorf("parse validated GitHub repository URL: %w", err)
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 {
		return "", errors.New("validated GitHub repository URL has an invalid path")
	}
	repositoryName := strings.TrimSuffix(parts[1], ".git")
	return "https://api.github.com/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(repositoryName), nil
}

// Получение или клонирование репозитория
func GetRepository(localPath string, repoURL string, token string) (*git.Repository, error) {
	return GetRepositoryContext(context.Background(), localPath, repoURL, token)
}

func GetRepositoryContext(ctx context.Context, localPath string, repoURL string, token string) (*git.Repository, error) {
	var repo *git.Repository
	err := withLocalRepositoryLockContext(ctx, localPath, func() error {
		activePath, err := resolveLocalRepositoryPath(localPath)
		if err != nil {
			return err
		}
		repo, err = getRepository(ctx, activePath, repoURL, token)
		return err
	})
	return repo, err
}

func getRepository(ctx context.Context, localPath string, repoURL string, token string) (*git.Repository, error) {
	repoURL, err := validateGitHubRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	if err := rejectUnsafePathComponents(localPath); err != nil {
		return nil, err
	}

	dotGitPath := filepath.Join(localPath, ".git")
	if err := rejectUnsafePathComponents(dotGitPath); err != nil {
		return nil, fmt.Errorf("local repository metadata path is unsafe: %w", err)
	}

	var auth *githttp.BasicAuth
	if token != "" {
		auth = &githttp.BasicAuth{
			Username: "x-access-token",
			Password: token,
		}
	}

	if _, err := os.Stat(dotGitPath); errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(localPath); statErr == nil {
			return preserveAndCloneRepositoryContext(ctx, localPath, "uninitialized", repoURL, auth, nil)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		return cloneOrInitializeRepositoryContext(ctx, localPath, repoURL, auth, nil)
	} else if err != nil {
		return nil, err
	}

	repo, err := git.PlainOpen(localPath)
	if err != nil {
		return preserveAndCloneRepositoryContext(ctx, localPath, "damaged", repoURL, auth, nil)
	}
	if err := repositoryOriginMatches(repo, repoURL); err != nil {
		backupPath, preserveErr := preserveLocalRepository(localPath, "repository-changed")
		if preserveErr != nil {
			return nil, fmt.Errorf("%w; preservation failed: %v", err, preserveErr)
		}
		return nil, &repositoryPreservedError{path: backupPath}
	}

	head, headErr := repo.Head()
	if headErr == nil {
		_, headErr = repo.CommitObject(head.Hash())
	}
	if headErr == nil {
		return repo, nil
	}
	branches, err := localRepositoryRemoteBranchesContext(ctx, repo, auth)
	if err != nil {
		return nil, fmt.Errorf("local repository has no usable HEAD (%v); could not inspect remote branches: %w", headErr, err)
	}
	if len(branches) == 0 && errors.Is(headErr, plumbing.ErrReferenceNotFound) {
		return repo, nil
	}
	return preserveAndCloneRepositoryContext(ctx, localPath, "damaged", repoURL, auth, branches)
}

func localRepositoryRemoteBranches(repo *git.Repository, auth *githttp.BasicAuth) ([]plumbing.ReferenceName, error) {
	return localRepositoryRemoteBranchesContext(context.Background(), repo, auth)
}

func localRepositoryRemoteBranchesContext(ctx context.Context, repo *git.Repository, auth *githttp.BasicAuth) ([]plumbing.ReferenceName, error) {
	remote, err := repo.Remote("origin")
	if err != nil {
		return nil, err
	}
	refs, err := remote.ListContext(ctx, &git.ListOptions{Auth: auth})
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	branches := make([]plumbing.ReferenceName, 0, len(refs))
	var defaultBranch plumbing.ReferenceName
	var headHash plumbing.Hash
	for _, ref := range refs {
		if ref.Name() == plumbing.HEAD {
			if ref.Type() == plumbing.SymbolicReference {
				defaultBranch = ref.Target()
			} else if ref.Type() == plumbing.HashReference {
				headHash = ref.Hash()
			}
			continue
		}
		if ref.Name().IsBranch() {
			branches = append(branches, ref.Name())
		}
	}
	if defaultBranch == "" && headHash != plumbing.ZeroHash {
		for _, branch := range branches {
			for _, ref := range refs {
				if ref.Name() == branch && ref.Hash() == headHash {
					defaultBranch = branch
					break
				}
			}
			if defaultBranch != "" {
				break
			}
		}
	}
	for index, branch := range branches {
		if branch == defaultBranch {
			branches[0], branches[index] = branches[index], branches[0]
			break
		}
	}
	return branches, nil
}

func preserveAndCloneRepository(localPath, reason, repoURL string, auth *githttp.BasicAuth, branches []plumbing.ReferenceName) (*git.Repository, error) {
	return preserveAndCloneRepositoryContext(context.Background(), localPath, reason, repoURL, auth, branches)
}

func preserveAndCloneRepositoryContext(ctx context.Context, localPath, reason, repoURL string, auth *githttp.BasicAuth, branches []plumbing.ReferenceName) (*git.Repository, error) {
	backupPath, err := preserveLocalRepository(localPath, reason)
	if err != nil {
		return nil, fmt.Errorf("could not preserve local repository: %w", err)
	}
	activePath := localPath
	if _, err := os.Lstat(localPath); err == nil {
		activePath, err = allocateRecoveredRepositoryPath(localPath)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	repo, err := cloneOrInitializeRepositoryContext(ctx, activePath, repoURL, auth, branches)
	if err != nil {
		return nil, fmt.Errorf("local repository was preserved at %q; could not initialize the configured repository: %w", backupPath, err)
	}
	if activePath != localPath {
		if err := writeActiveRepositoryPath(localPath, activePath); err != nil {
			return nil, fmt.Errorf("repository was initialized at %q but its active path could not be saved: %w", activePath, err)
		}
	}
	return repo, nil
}

func allocateRecoveredRepositoryPath(localPath string) (string, error) {
	parent := filepath.Dir(localPath)
	base := filepath.Base(localPath)
	for attempt := 0; attempt < 100; attempt++ {
		suffix := time.Now().Format("20060102-150405.000000000")
		if attempt > 0 {
			suffix += fmt.Sprintf("-%d", attempt)
		}
		recoveredPath := filepath.Join(parent, base+".recovered."+suffix)
		if _, err := os.Lstat(recoveredPath); errors.Is(err, os.ErrNotExist) {
			return recoveredPath, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("could not find an unused path for the recovered repository")
}

func writeActiveRepositoryPath(localPath, activePath string) error {
	activeName := filepath.Base(activePath)
	if filepath.Base(activeName) != activeName || !strings.HasPrefix(activeName, LocalRepoFolder+".recovered.") {
		return fmt.Errorf("unsafe active repository path %q", activeName)
	}
	markerPath := filepath.Join(filepath.Dir(localPath), LocalRepoFolder+".active")
	return writeFileAtomically(markerPath, []byte(activeName+"\n"), 0o600)
}

func resolveLocalRepositoryPath(localPath string) (string, error) {
	parent := filepath.Dir(localPath)
	markerPath := filepath.Join(parent, LocalRepoFolder+".active")
	if err := rejectUnsafePathComponents(markerPath); err != nil {
		return "", err
	}
	data, err := os.ReadFile(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return localPath, nil
	}
	if err != nil {
		return "", fmt.Errorf("read active repository path: %w", err)
	}
	activeName := strings.TrimSpace(string(data))
	if filepath.Base(activeName) != activeName || !strings.HasPrefix(activeName, LocalRepoFolder+".recovered.") {
		return "", fmt.Errorf("invalid active repository marker %q", markerPath)
	}
	activePath := filepath.Join(parent, activeName)
	if err := rejectUnsafePathComponents(activePath); err != nil {
		return "", err
	}
	info, err := os.Stat(activePath)
	if err != nil {
		return "", fmt.Errorf("active repository path %q is unavailable: %w", activePath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("active repository path %q is not a directory", activePath)
	}
	return activePath, nil
}

func cloneOrInitializeRepository(localPath, repoURL string, auth *githttp.BasicAuth, branches []plumbing.ReferenceName) (*git.Repository, error) {
	return cloneOrInitializeRepositoryContext(context.Background(), localPath, repoURL, auth, branches)
}

func cloneOrInitializeRepositoryContext(ctx context.Context, localPath, repoURL string, auth *githttp.BasicAuth, branches []plumbing.ReferenceName) (*git.Repository, error) {
	var err error
	if len(branches) == 0 {
		probe, probeErr := initializeRepositoryWithRemote(localPath, repoURL)
		if probeErr != nil {
			return nil, fmt.Errorf("inspect repository after clone failed: %w", probeErr)
		}
		branches, err = localRepositoryRemoteBranchesContext(ctx, probe, auth)
		if err != nil {
			return nil, fmt.Errorf("inspect remote branches after clone failed: %w", err)
		}
		if len(branches) == 0 {
			return probe, nil
		}
		if _, err := preserveLocalRepository(localPath, "clone-probe"); err != nil {
			return nil, fmt.Errorf("could not prepare repository for branch clone: %w", err)
		}
	}
	for _, branch := range branches {
		repo, branchErr := git.PlainCloneContext(ctx, localPath, false, &git.CloneOptions{
			URL:           repoURL,
			Auth:          auth,
			ReferenceName: branch,
			SingleBranch:  true,
			Depth:         gitHistoryDepth,
			Tags:          git.NoTags,
		})
		if branchErr == nil {
			return repo, nil
		}
		if !errors.Is(branchErr, plumbing.ErrReferenceNotFound) {
			return nil, fmt.Errorf("clone branch %q: %w", branch, branchErr)
		}
		err = branchErr
	}
	return nil, err
}

func initializeRepositoryWithRemote(localPath, repoURL string) (*git.Repository, error) {
	repo, err := git.PlainInit(localPath, false)
	if err != nil {
		return nil, fmt.Errorf("initialize empty remote repository: %w", err)
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{repoURL}}); err != nil {
		return nil, fmt.Errorf("configure empty remote repository: %w", err)
	}
	return repo, nil
}

func repositoryOriginMatches(repo *git.Repository, configuredURL string) error {
	remote, err := repo.Remote("origin")
	if err != nil {
		return fmt.Errorf("local repository has no origin remote; refusing to use it")
	}
	remoteConfig := remote.Config()
	if len(remoteConfig.URLs) != 1 {
		return fmt.Errorf("local repository has an ambiguous origin; refusing to use it")
	}
	originURL, err := validateGitHubRepoURL(remoteConfig.URLs[0])
	if err != nil || originURL != configuredURL {
		return fmt.Errorf("local repository origin does not match the configured repository")
	}
	return nil
}

type repositoryPreservedError struct {
	path string
}

func (err *repositoryPreservedError) Error() string {
	return fmt.Sprintf("local repository data was preserved at %q; retry to use the configured repository", err.path)
}

func preserveLocalRepository(localPath, reason string) (string, error) {
	return preserveLocalRepositoryWithRename(localPath, reason, os.Rename)
}

func preserveLocalRepositoryWithRename(localPath, reason string, rename func(string, string) error) (string, error) {
	parent := filepath.Dir(localPath)
	base := filepath.Base(localPath)
	for attempt := 0; attempt < 100; attempt++ {
		suffix := time.Now().Format("20060102-150405.000000000")
		if attempt > 0 {
			suffix += fmt.Sprintf("-%d", attempt)
		}
		backupPath := filepath.Join(parent, base+"."+reason+"."+suffix)
		if _, err := os.Lstat(backupPath); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := rename(localPath, backupPath); err != nil {
			renameErr := err
			if copyErr := copyRepositoryDirectory(localPath, backupPath); copyErr != nil {
				return "", fmt.Errorf("rename failed: %v; copy to %q failed: %w", renameErr, backupPath, copyErr)
			}
		}
		return backupPath, nil
	}
	return "", fmt.Errorf("could not find an unused backup name for local repository")
}

func copyRepositoryDirectory(source, destination string) error {
	sourceInfo, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if sourceInfo.Mode()&os.ModeSymlink != 0 || isReparsePoint(sourceInfo) || !sourceInfo.IsDir() {
		return fmt.Errorf("repository source is not a regular directory: %q", source)
	}
	if err := os.Mkdir(destination, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		info, err := os.Lstat(sourcePath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info) {
			return fmt.Errorf("repository contains an unsupported reparse point: %q", sourcePath)
		}
		if info.IsDir() {
			if err := copyRepositoryDirectory(sourcePath, destinationPath); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("repository contains a non-regular file: %q", sourcePath)
		}
		if err := CopyFile(sourcePath, destinationPath); err != nil {
			return fmt.Errorf("copy repository file %q: %w", sourcePath, err)
		}
	}
	return nil
}

func getRepositoryStatusWithRetries(localPath, repoURL, token string, attempts int, interval time.Duration, wait func(time.Duration)) (string, error) {
	return retryRepositoryStatus(attempts, interval, wait, func() (string, error) {
		if _, err := GetRepository(localPath, repoURL, token); err != nil {
			return "", &repositoryStatusError{stage: "repository", err: err}
		}
		activePath, err := resolveLocalRepositoryPath(localPath)
		if err != nil {
			return "", &repositoryStatusError{stage: "repository", err: err}
		}
		status, err := CheckRepoStatus(activePath, token)
		if err != nil {
			return "", &repositoryStatusError{stage: "status", err: err}
		}
		return status, nil
	})
}

func getRepositoryStatusWithRetriesContext(ctx context.Context, localPath, repoURL, token string, attempts int, interval time.Duration) (string, error) {
	wait := func(duration time.Duration) {
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	return retryRepositoryStatus(attempts, interval, wait, func() (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := GetRepositoryContext(ctx, localPath, repoURL, token); err != nil {
			return "", &repositoryStatusError{stage: "repository", err: err}
		}
		activePath, err := resolveLocalRepositoryPath(localPath)
		if err != nil {
			return "", &repositoryStatusError{stage: "repository", err: err}
		}
		status, err := CheckRepoStatusContext(ctx, activePath, token)
		if err != nil {
			return "", &repositoryStatusError{stage: "status", err: err}
		}
		return status, nil
	})
}

type repositoryStatusError struct {
	stage string
	err   error
}

func (err *repositoryStatusError) Error() string {
	return err.err.Error()
}

func (err *repositoryStatusError) Unwrap() error {
	return err.err
}

func retryRepositoryStatus(attempts int, interval time.Duration, wait func(time.Duration), check func() (string, error)) (string, error) {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		status, err := check()
		if err == nil {
			return status, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		var preservedErr *repositoryPreservedError
		if errors.As(err, &preservedErr) {
			break
		}
		if attempt+1 < attempts {
			wait(interval)
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("попытки подключения к репозиторию не выполнялись")
	}
	return "", lastErr
}

// Git Pull (скачивание изменений)
func GitPull(localPath string, token string, force bool) error {
	return GitPullContext(context.Background(), localPath, token, force)
}

func GitPullContext(ctx context.Context, localPath string, token string, force bool) error {
	repo, err := git.PlainOpen(localPath)
	if err != nil {
		return err
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return err
	}
	var auth *githttp.BasicAuth
	if token != "" {
		auth = &githttp.BasicAuth{
			Username: "x-access-token",
			Password: token,
		}
	}

	if !force {
		status, err := worktree.Status()
		if err != nil {
			return err
		}
		if !status.IsClean() {
			return errors.New("local Git working copy has uncommitted changes; Pull was cancelled")
		}
	}

	head, err := repo.Head()
	if err != nil {
		if force && errors.Is(err, plumbing.ErrReferenceNotFound) {
			return errors.New("remote repository has no commits yet; use Push to initialize it")
		}
		return err
	}
	repoConfig, err := repo.Config()
	if err != nil {
		return err
	}
	branchName := head.Name().Short()
	branch, ok := repoConfig.Branches[branchName]
	if !ok || branch.Remote == "" || branch.Merge == "" {
		return fmt.Errorf("current Git branch %q is not tracking a remote branch", branchName)
	}
	remoteRefName := plumbing.NewRemoteReferenceName(branch.Remote, branch.Merge.Short())

	if force {
		refspec := gitconfig.RefSpec(fmt.Sprintf("+%s:%s", branch.Merge, remoteRefName))
		err = repo.FetchContext(ctx, &git.FetchOptions{
			RemoteName: branch.Remote,
			RefSpecs:   []gitconfig.RefSpec{refspec},
			Auth:       auth,
			Force:      true,
			Depth:      gitHistoryDepth,
			Tags:       git.NoTags,
		})
		if err != nil && err != git.NoErrAlreadyUpToDate {
			return fmt.Errorf("fetch remote branch %q: %w", remoteRefName, err)
		}
		remoteRef, err := repo.Reference(remoteRefName, true)
		if err != nil {
			return fmt.Errorf("remote branch %q was not found after fetch: %w", remoteRefName, err)
		}
		if err := worktree.Reset(&git.ResetOptions{
			Commit: remoteRef.Hash(),
			Mode:   git.HardReset,
		}); err != nil {
			return fmt.Errorf("reset local branch to remote commit %s: %w", remoteRef.Hash(), err)
		}
		return nil
	}

	refspec := gitconfig.RefSpec(fmt.Sprintf("+%s:%s", branch.Merge, remoteRefName))
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: branch.Remote,
		RefSpecs:   []gitconfig.RefSpec{refspec},
		Auth:       auth,
		Force:      true,
		Depth:      gitHistoryDepth,
		Tags:       git.NoTags,
	})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		return fmt.Errorf("fetch remote branch %q: %w", remoteRefName, err)
	}
	remoteRef, err := repo.Reference(remoteRefName, true)
	if err != nil {
		return fmt.Errorf("remote branch %q was not found after fetch: %w", remoteRefName, err)
	}
	localCommit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	remoteCommit, err := repo.CommitObject(remoteRef.Hash())
	if err != nil {
		return err
	}
	isFastForward, err := localCommit.IsAncestor(remoteCommit)
	if err != nil {
		return err
	}
	if !isFastForward {
		return errors.New("remote branch is not a fast-forward; Pull was cancelled")
	}
	return worktree.Reset(&git.ResetOptions{Commit: remoteRef.Hash(), Mode: git.HardReset})
}

func ensureCleanWorktree(localPath string) error {
	repo, err := git.PlainOpen(localPath)
	if err != nil {
		return err
	}
	worktree, err := repo.Worktree()
	if err != nil {
		return err
	}
	status, err := worktree.Status()
	if err != nil {
		return err
	}
	if !status.IsClean() {
		return errors.New("local Git working copy has uncommitted changes")
	}
	return nil
}

// Git Push (отправка изменений)
func GitPush(localPath string, token string, message string, selectedPaths []string, force bool) error {
	return GitPushContext(context.Background(), localPath, token, message, selectedPaths, force)
}

func GitPushContext(ctx context.Context, localPath string, token string, message string, selectedPaths []string, force bool) error {
	return GitPushContextWithExclusions(ctx, localPath, token, message, selectedPaths, force, syncExclusions{})
}

func GitPushContextWithExclusions(ctx context.Context, localPath string, token string, message string, selectedPaths []string, force bool, exclusions syncExclusions) error {
	repo, err := git.PlainOpen(localPath)
	if err != nil {
		return err
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return err
	}

	trackedPaths, err := trackedRepositoryFiles(localPath, int64(MaxPushFileSizeMB)*1024*1024)
	if err != nil {
		return err
	}
	status, err := worktree.Status()
	if err != nil {
		return err
	}
	for path, fileStatus := range status {
		if fileStatus.Staging != git.Unmodified && fileStatus.Staging != git.Untracked {
			if err := worktree.Reset(&git.ResetOptions{Mode: git.MixedReset, Files: []string{filepath.ToSlash(path)}}); err != nil {
				return fmt.Errorf("unstage local change at %q before synchronizing: %w", path, err)
			}
		}
	}

	pathsToStage := make(map[string]struct{}, len(selectedPaths)+len(trackedPaths))
	trackedPathSet := make(map[string]struct{}, len(trackedPaths))
	for _, path := range selectedPaths {
		pathsToStage[filepath.ToSlash(path)] = struct{}{}
	}
	for _, path := range trackedPaths {
		path = filepath.ToSlash(path)
		pathsToStage[path] = struct{}{}
		trackedPathSet[path] = struct{}{}
	}
	for path := range pathsToStage {
		if exclusions.ignores(path) {
			continue
		}
		fullPath, err := securePathUnder(localPath, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		info, err := os.Lstat(fullPath)
		if errors.Is(err, os.ErrNotExist) {
			if _, wasTracked := trackedPathSet[path]; wasTracked {
				if _, err := worktree.Remove(path); err != nil {
					return fmt.Errorf("stage removal of %q: %w", path, err)
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info) || !info.Mode().IsRegular() {
			return fmt.Errorf("selected-folder file is not regular: %q", path)
		}
		if info.Size() > int64(MaxPushFileSizeMB)*1024*1024 {
			continue
		}
		if _, err := worktree.Add(path); err != nil {
			return fmt.Errorf("stage selected-folder file %q: %w", path, err)
		}
	}

	_, err = worktree.Commit(message, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "WoW Sync Launcher",
			Email: "launcher@wow.local",
			When:  time.Now(),
		},
	})
	if err != nil {
		status, statusErr := worktree.Status()
		if statusErr != nil {
			return fmt.Errorf("не удалось проверить изменения после ошибки commit: %w", statusErr)
		}
		if !status.IsClean() {
			return err
		}
	}

	head, err := repo.Head()
	if err != nil {
		return err
	}
	repoConfig, err := repo.Config()
	if err != nil {
		return err
	}
	remoteName := "origin"
	destination := head.Name()
	if branch, ok := repoConfig.Branches[head.Name().Short()]; ok {
		if branch.Remote != "" {
			remoteName = branch.Remote
		}
		if branch.Merge != "" {
			destination = branch.Merge
		}
	}

	var auth *githttp.BasicAuth
	if token != "" {
		auth = &githttp.BasicAuth{
			Username: "x-access-token",
			Password: token,
		}
	}

	err = repo.PushContext(ctx, &git.PushOptions{
		RemoteName: remoteName,
		RefSpecs:   []gitconfig.RefSpec{gitconfig.RefSpec(fmt.Sprintf("%s:%s", head.Name(), destination))},
		Auth:       auth,
		Force:      force,
	})

	if err == git.NoErrAlreadyUpToDate {
		return nil
	}
	return err
}

// CheckRepoStatus compares the local working tree and branch with the remote branch.
func CheckRepoStatus(localPath string, token string) (string, error) {
	return CheckRepoStatusContext(context.Background(), localPath, token)
}

func CheckRepoStatusContext(ctx context.Context, localPath string, token string) (string, error) {
	repo, err := git.PlainOpen(localPath)
	if err != nil {
		return "", err
	}

	head, err := repo.Head()
	if err != nil {
		return "", err
	}

	repoConfig, err := repo.Config()
	if err != nil {
		return "", err
	}

	branchName := head.Name().Short()
	branch, ok := repoConfig.Branches[branchName]
	if !ok || branch.Remote == "" || branch.Merge == "" {
		return "", fmt.Errorf("ветка %q не связана с удаленной веткой", branchName)
	}

	var auth *githttp.BasicAuth
	if token != "" {
		auth = &githttp.BasicAuth{
			Username: "x-access-token",
			Password: token,
		}
	}

	remoteRefName := plumbing.NewRemoteReferenceName(branch.Remote, branch.Merge.Short())
	refspec := gitconfig.RefSpec(fmt.Sprintf("+%s:%s", branch.Merge, remoteRefName))
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: branch.Remote,
		RefSpecs:   []gitconfig.RefSpec{refspec},
		Auth:       auth,
		Depth:      gitHistoryDepth,
		Tags:       git.NoTags,
	})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		return "", fmt.Errorf("не удалось получить статус удаленного репозитория: %w", err)
	}

	remoteRef, err := repo.Reference(remoteRefName, true)
	if err != nil {
		return "", fmt.Errorf("не удалось найти удаленную ветку %q: %w", remoteRefName, err)
	}

	localCommit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return "", err
	}
	remoteCommit, err := repo.CommitObject(remoteRef.Hash())
	if err != nil {
		return "", err
	}

	remoteAhead := false
	localAhead := false
	if localCommit.Hash != remoteCommit.Hash {
		localIsAncestor, localErr := localCommit.IsAncestor(remoteCommit)
		remoteIsAncestor, remoteErr := remoteCommit.IsAncestor(localCommit)
		if isShallowHistoryGap(localErr) || isShallowHistoryGap(remoteErr) {
			remoteAhead = true
			localAhead = true
		} else {
			if localErr != nil {
				return "", localErr
			}
			if remoteErr != nil {
				return "", remoteErr
			}
			remoteAhead = localIsAncestor
			localAhead = remoteIsAncestor
			if !remoteAhead && !localAhead {
				remoteAhead = true
				localAhead = true
			}
		}
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return "", err
	}

	status, err := worktree.Status()
	if err != nil {
		return "", err
	}

	return classifyRepoStatus(remoteAhead, localAhead, !status.IsClean()), nil
}

func isShallowHistoryGap(err error) bool {
	return errors.Is(err, plumbing.ErrObjectNotFound)
}

func classifyRepoStatus(remoteAhead, localAhead, hasLocalChanges bool) string {
	if remoteAhead && (localAhead || hasLocalChanges) {
		return RepoStatusConflict
	}
	if remoteAhead {
		return RepoStatusCloudNewer
	}
	if localAhead || hasLocalChanges {
		return RepoStatusLocalNewer
	}
	return RepoStatusSynced
}
