package expoimport

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"xprem/config"
	"xprem/internal/blobsweep"
	"xprem/internal/bucket"
	"xprem/internal/database"
	"xprem/internal/database/postgres"
	"xprem/internal/database/postgres/pgdb"
	"xprem/internal/objectstore"
	"xprem/internal/providers/expo"
	"xprem/internal/repository"
	"xprem/internal/services"
	"xprem/internal/types"
	update2 "xprem/internal/update"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	raceDuration     = 4 * time.Second
	raceHold         = 500 * time.Millisecond
	racePublishers   = 4
	raceSharedBlobs  = 24
	raceBlobsPerPush = 3
)

func jitter(max time.Duration) {
	time.Sleep(time.Duration(rand.Int64N(int64(max))))
}

// raceStore fails a promotion now and then, and answers late: what it says of
// a key may no longer be true.
type raceStore struct {
	objectstore.Store
	afterFound func(key string)
}

func (s *raceStore) PresignPut(_ context.Context, key string) (*objectstore.UploadRequest, error) {
	return &objectstore.UploadRequest{URL: key, Method: "PUT"}, nil
}

func (s *raceStore) Exists(ctx context.Context, key string) (bool, error) {
	exists, err := s.Store.Exists(ctx, key)
	if exists && s.afterFound != nil {
		s.afterFound(key)
	}
	jitter(10 * time.Millisecond)
	return exists, err
}

func (s *raceStore) Copy(ctx context.Context, from, to string) error {
	if strings.Contains(to, "/cas/") && rand.IntN(10) == 0 {
		return errors.New("injected copy failure")
	}
	return s.Store.Copy(ctx, from, to)
}

// raceDeleter deletes for the sweep, which now and then dies while the store
// still runs the delete, or never hears its answer.
type raceDeleter struct {
	blobs   *bucket.BlobStore
	deleted atomic.Int64
	late    sync.WaitGroup
}

var errInjectedSweepCrash = errors.New("injected sweep crash")

func (d *raceDeleter) DeleteMany(ctx context.Context, appId string, hashes []string) (map[string]error, error) {
	jitter(20 * time.Millisecond)
	if rand.IntN(10) == 0 {
		d.late.Go(func() {
			jitter(40 * time.Millisecond)
			_, _ = d.blobs.DeleteMany(context.Background(), appId, hashes)
		})
		return nil, errInjectedSweepCrash
	}
	failures, err := d.blobs.DeleteMany(ctx, appId, hashes)
	if err != nil || len(failures) > 0 {
		return failures, err
	}
	d.deleted.Add(int64(len(hashes)))
	if rand.IntN(10) == 0 {
		failures[hashes[0]] = context.DeadlineExceeded
	}
	return failures, nil
}

type raceHarness struct {
	t          *testing.T
	pool       *pgxpool.Pool
	appId      string
	store      objectstore.Store
	slow       *raceStore
	rawBlobs   *bucket.BlobStore
	branches   *services.BranchService
	deployment *services.DeploymentService
	importer   *Service

	mu        sync.Mutex
	failures  []string
	published []types.Update

	publishes, republishes, imports, branchDeletes atomic.Int64
}

func newRaceHarness(t *testing.T) *raceHarness {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	t.Setenv("ADMIN_EMAIL", "seed-admin@example.com")
	t.Setenv("ADMIN_PASSWORD", "Sup3rSecret!")
	t.Setenv("DB_URL", dbURL)
	t.Setenv("BASE_URL", "http://localhost:3000")
	postgres.RunDBMigrations(dbURL)
	poolConfig, err := pgxpool.ParseConfig(dbURL)
	require.NoError(t, err)
	poolConfig.MaxConns = 16
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	engine := &database.Engine{Queries: pgdb.New(pool), DB: pool}

	directory := t.TempDir()
	local := objectstore.Open(objectstore.ModeLocal, directory)
	slow := &raceStore{Store: local}
	bucket.UseObjectStore(slow)
	served := bucket.GetBucket()

	branchRepo := repository.NewPostgresBranchRepository(engine)
	updateRepo := repository.NewPostgresUpdateRepository(engine)
	branches := services.NewBranchService(branchRepo, repository.NewPostgresChannelRepository(engine), updateRepo,
		repository.NewPostgresRolloutRepository(engine), served.UpdateStore, served.PatchStore)
	h := &raceHarness{
		t:        t,
		pool:     pool,
		appId:    uuid.NewString(),
		store:    local,
		slow:     slow,
		rawBlobs: bucket.Open(objectstore.ModeLocal, directory, "").BlobStore,
		branches: branches,
		deployment: services.NewDeploymentService(branches, services.NewUpdateService(updateRepo), updateRepo,
			served.BlobStore, served.UpdateStore, nil),
		importer: &Service{branches: branches, updateRepo: updateRepo, blobStore: served.BlobStore, updateStore: served.UpdateStore},
	}
	_, err = pool.Exec(context.Background(), "INSERT INTO apps (id, name) VALUES ($1, $2)", h.appId, "blob-sweep-race")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM apps WHERE id = $1", h.appId)
		require.NoError(t, err)
	})
	return h
}

func (h *raceHarness) fail(format string, args ...any) {
	failure := fmt.Sprintf(format, args...)
	// Two updates a branch gets in the same millisecond draw the same id.
	if strings.Contains(failure, `"pk_updates"`) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures = append(h.failures, failure)
}

func raceHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sharedContents() []string {
	picked := rand.Perm(raceSharedBlobs)[:raceBlobsPerPush]
	contents := make([]string, len(picked))
	for i, index := range picked {
		contents[i] = "shared-" + strconv.Itoa(index)
	}
	return contents
}

// publish runs one publish as eoas does, retrying the last step while the
// store fails under it.
func (h *raceHarness) publish(branch, launch string) *types.Update {
	ctx := context.Background()
	const metadata = `{"version":0,"bundler":"metro","fileMetadata":{"ios":{"bundle":"bundles/launch.hbc","assets":[]}}}`
	content := map[string]string{"metadata.json": metadata, "expoConfig.json": `{"name":"race"}`, "bundles/launch.hbc": launch}
	files := []services.FileUploadItem{
		{Path: "metadata.json", Hash: raceHash(metadata), Role: services.FileRoleConfig},
		{Path: "expoConfig.json", Hash: raceHash(content["expoConfig.json"]), Role: services.FileRoleConfig},
		{Path: "bundles/launch.hbc", Hash: raceHash(launch), Key: "launch", Ext: "hbc", Role: services.FileRoleLaunch},
	}
	for _, shared := range sharedContents() {
		content["assets/"+shared] = shared
		files = append(files, services.FileUploadItem{Path: "assets/" + shared, Hash: raceHash(shared), Key: shared, Ext: "png", Role: services.FileRoleAsset})
	}
	resp, err := h.deployment.RequestUploadURLs(ctx, services.RequestUploadURLParams{
		RequestID: branch, AppID: h.appId, BranchName: branch, Platform: types.PlatformIOS, RuntimeVersion: "1", Files: files,
	})
	if err != nil {
		h.fail("publish on %s: requesting uploads: %v", branch, err)
		return nil
	}
	for _, request := range resp.UploadRequests {
		if err := h.store.Put(ctx, request.RequestUploadUrl, strings.NewReader(content[request.FilePath])); err != nil {
			h.fail("publish on %s: uploading %s: %v", branch, request.FilePath, err)
			return nil
		}
	}
	update := types.Update{AppId: h.appId, Branch: branch, RuntimeVersion: "1", UpdateId: strconv.FormatInt(resp.UpdateID, 10)}
	for attempt := 0; ; attempt++ {
		_, err = h.deployment.ProcessUploadedUpdate(ctx, services.ProcessUpdateParams{
			RequestID: branch, AppID: h.appId, BranchName: branch, Platform: types.PlatformIOS, RuntimeVersion: "1", UpdateID: update.UpdateId,
		})
		if !errors.Is(err, update2.ErrBlobVerificationUnavailable) || attempt == 20 {
			break
		}
	}
	if err != nil {
		h.fail("publish on %s: %v", branch, err)
		return nil
	}
	h.publishes.Add(1)
	h.mu.Lock()
	h.published = append(h.published, update)
	h.mu.Unlock()
	return &update
}

// A publisher owns its branches: it publishes on them, republishes its own
// updates and deletes the branches, one step at a time.
func (h *raceHarness) runPublisher(running context.Context, worker int) {
	ctx := context.Background()
	for n := 0; running.Err() == nil; n++ {
		branch := fmt.Sprintf("publisher-%d-%d", worker, n%2)
		update := h.publish(branch, fmt.Sprintf("launch-%d-%d", worker, n))
		if update == nil {
			continue
		}
		if rand.IntN(3) == 0 {
			if _, err := h.deployment.RepublishUpdate(ctx, update, types.PlatformIOS, "commit", nil); err != nil {
				h.fail("republish on %s: %v", branch, err)
			} else {
				h.republishes.Add(1)
			}
		}
		if rand.IntN(2) == 0 {
			if err := h.branches.DeleteBranch(ctx, branch, h.appId); err != nil {
				h.fail("deleting %s: %v", branch, err)
			} else {
				h.branchDeletes.Add(1)
			}
		}
	}
}

// The stranger republishes updates of branches it does not own, so it meets
// their deletion. It may be refused, never left with a broken update.
func (h *raceHarness) runStranger(running context.Context) {
	ctx := context.Background()
	for running.Err() == nil {
		h.mu.Lock()
		var update *types.Update
		if len(h.published) > 0 {
			update = &h.published[rand.IntN(len(h.published))]
		}
		h.mu.Unlock()
		if update == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		if _, err := h.deployment.RepublishUpdate(ctx, update, types.PlatformIOS, "commit", nil); err != nil {
			if strings.Contains(err.Error(), "deadlock") {
				h.fail("republish by a stranger on %s: %v", update.Branch, err)
			}
			continue
		}
		h.republishes.Add(1)
	}
}

func (h *raceHarness) importUpdate(branch, launch string, n int) error {
	asset := func(content string) map[string]any {
		httpmock.RegisterResponder("GET", "https://assets.eascdn.net/"+content, httpmock.NewStringResponder(http.StatusOK, content))
		return map[string]any{"key": content, "hash": raceHash(content), "contentType": "image/png", "fileExtension": ".png", "url": "https://assets.eascdn.net/" + content}
	}
	assets := []map[string]any{}
	for _, shared := range sharedContents() {
		assets = append(assets, asset(shared))
	}
	manifest, _ := json.Marshal(map[string]any{
		"id": uuid.NewString(), "createdAt": "2026-01-03T10:20:30.400Z", "runtimeVersion": "1",
		"launchAsset": asset(launch), "assets": assets, "metadata": map[string]any{},
		"extra": map[string]any{"expoClient": map[string]any{"name": "race"}},
	})
	permalink := "https://u.expo.dev/update/manifest/" + strconv.Itoa(n)
	httpmock.RegisterResponder("GET", permalink, func(*http.Request) (*http.Response, error) {
		resp := httpmock.NewBytesResponse(http.StatusOK, manifest)
		resp.Header.Set("Content-Type", "application/json")
		return resp, nil
	})
	skipReason, err := h.importer.importHistoryUpdate(context.Background(), h.appId, expo.HistoryUpdate{
		Id: uuid.NewString(), BranchName: branch, RuntimeVersion: "1", Platform: "ios", GitCommitHash: "commit",
		CreatedAt: time.Now().Add(time.Duration(n)*time.Second - 24*time.Hour).UTC().Format(time.RFC3339), ManifestPermalink: permalink,
	}, map[branchRuntime]bool{})
	if err == nil && skipReason != "" {
		err = errors.New(skipReason)
	}
	return err
}

func (h *raceHarness) runImporter(running context.Context) {
	for n := 0; running.Err() == nil; n++ {
		branch := fmt.Sprintf("imported-%d", n%2)
		err := h.importUpdate(branch, fmt.Sprintf("imported-launch-%d", n), n)
		if errors.Is(err, errHistoryBlobMissing) {
			continue
		}
		if err != nil {
			h.fail("import on %s: %v", branch, err)
			continue
		}
		h.imports.Add(1)
		if rand.IntN(2) == 0 {
			if err := h.branches.DeleteBranch(context.Background(), branch, h.appId); err != nil {
				h.fail("deleting %s: %v", branch, err)
			} else {
				h.branchDeletes.Add(1)
			}
		}
	}
}

func (h *raceHarness) runSweeper(running context.Context, sweeper *blobsweep.Sweeper) {
	for running.Err() == nil {
		// Now and then the backfill has to run again, against live traffic.
		if rand.IntN(10) == 0 {
			if _, err := h.pool.Exec(context.Background(), "DELETE FROM blob_backfills WHERE app_id = $1", h.appId); err != nil {
				h.fail("restarting the backfill: %v", err)
			}
		}
		if err := sweeper.Run(context.Background()); err != nil && !errors.Is(err, errInjectedSweepCrash) {
			h.fail("sweep: %v", err)
		}
		jitter(5 * time.Millisecond)
	}
}

// audit is what a device would find: every blob of every published update.
func (h *raceHarness) audit() {
	ctx := context.Background()
	rows, err := h.pool.Query(ctx, `
		SELECT u.branch_id, u.id, hash
		FROM updates u
		JOIN branches b ON b.id = u.branch_id, asset_mapping_blob_hashes(u.asset_mapping) AS hash
		WHERE b.app_id = $1 AND u.checked_at IS NOT NULL`, h.appId)
	if err != nil {
		h.fail("audit: %v", err)
		return
	}
	type reference struct {
		BranchID, UpdateID int64
		Hash               string
	}
	references, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reference])
	if err != nil {
		h.fail("audit: %v", err)
	}
	for _, ref := range references {
		stored, err := h.rawBlobs.Exists(ctx, h.appId, ref.Hash)
		if stored {
			continue
		}
		var alive bool
		if err == nil {
			err = h.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM updates WHERE branch_id = $1 AND id = $2)", ref.BranchID, ref.UpdateID).Scan(&alive)
		}
		if err != nil {
			h.fail("audit: %v", err)
		}
		if alive {
			h.fail("published update %d is missing blob %s", ref.UpdateID, ref.Hash)
		}
	}
}

func TestBlobSweepNeverBreaksAPublishedUpdate(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	h := newRaceHarness(t)
	engine := &database.Engine{Queries: pgdb.New(h.pool), DB: h.pool}
	deleter := &raceDeleter{blobs: bucket.GetBucket().BlobStore}
	sweeper := blobsweep.New(engine, deleter, config.BlobCleanupDelete, 0, raceHold-20*time.Millisecond, 20*time.Millisecond)

	running, stop := context.WithTimeout(context.Background(), raceDuration)
	defer stop()
	var actors sync.WaitGroup
	run := func(actor func()) {
		actors.Add(1)
		go func() {
			defer actors.Done()
			actor()
		}()
	}
	for worker := range racePublishers {
		run(func() { h.runPublisher(running, worker) })
	}
	run(func() { h.runStranger(running) })
	run(func() { h.runImporter(running) })
	run(func() { h.runSweeper(running, sweeper) })
	run(func() {
		for running.Err() == nil {
			h.audit()
		}
	})
	actors.Wait()
	deleter.late.Wait()
	time.Sleep(raceHold)

	quiet := context.Background()
	final := blobsweep.New(engine, bucket.GetBucket().BlobStore, config.BlobCleanupDelete, 0, time.Minute, 0)
	require.NoError(t, final.Run(quiet))
	h.audit()

	h.mu.Lock()
	failures := h.failures
	h.mu.Unlock()
	if len(failures) > 0 {
		t.Fatalf("%d failure(s), first ones:\n%s", len(failures), strings.Join(failures[:min(len(failures), 10)], "\n"))
	}
	var unreferenced int
	require.NoError(t, h.pool.QueryRow(quiet, `
		SELECT count(*) FROM tracked_blobs tracked
		WHERE tracked.app_id = $1
		  AND NOT EXISTS (SELECT 1 FROM update_blobs refs WHERE refs.app_id = tracked.app_id AND refs.hash = tracked.hash)`,
		h.appId).Scan(&unreferenced))
	assert.Zero(t, unreferenced, "blobs without a reference survived the sweep")
	t.Logf("%d publishes, %d republishes, %d imports, %d branch deletes, %d blobs swept",
		h.publishes.Load(), h.republishes.Load(), h.imports.Load(), h.branchDeletes.Load(), deleter.deleted.Load())
	for name, count := range map[string]int64{
		"publish": h.publishes.Load(), "republish": h.republishes.Load(), "import": h.imports.Load(),
		"branch delete": h.branchDeletes.Load(), "swept blob": deleter.deleted.Load(),
	} {
		assert.Positive(t, count, "the run saw no %s", name)
	}
}

func TestASweepRightAfterABlobIsFoundDoesNotBreakTheUpdate(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	h := newRaceHarness(t)
	ctx := context.Background()
	engine := &database.Engine{Queries: pgdb.New(h.pool), DB: h.pool}
	sweeper := blobsweep.New(engine, bucket.GetBucket().BlobStore, config.BlobCleanupDelete, 0, time.Minute, 0)

	launchKey := bucket.BlobObjectKey(h.appId, raceHash("launch"))
	n := 0
	for name, reuse := range map[string]func(){
		"publish": func() { h.publish("publish", "launch") },
		"import":  func() { n++; require.NoError(t, h.importUpdate("import", "launch", n)) },
	} {
		// The first look decides on an upload, the second on the publish.
		for sweptLook := int64(1); sweptLook <= 2; sweptLook++ {
			require.NotNil(t, h.publish("old", "launch"), h.failures)
			require.NoError(t, h.branches.DeleteBranch(ctx, "old", h.appId))
			var looks atomic.Int64
			h.slow.afterFound = func(key string) {
				if key == launchKey && looks.Add(1) == sweptLook {
					assert.NoError(t, sweeper.Run(ctx))
				}
			}
			reuse()
			h.slow.afterFound = nil
			h.audit()
			require.Empty(t, h.failures, "%s, look %d", name, sweptLook)
			require.GreaterOrEqual(t, looks.Load(), sweptLook)
			require.NoError(t, h.branches.DeleteBranch(ctx, name, h.appId))
		}
	}
}
