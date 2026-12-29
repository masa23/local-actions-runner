package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

var (
	errOfferDeclined    = errors.New("GitHub declined job acquisition")
	errOfferUnavailable = errors.New("runner offer is not eligible")
	errOfferInterrupted = errors.New("runner offer processing was interrupted")
	errOfferUnconfirmed = errors.New("runner exited before GitHub confirmed the offered job")
)

func main() {
	repo := flag.String("repo", "", "GitHub repository (owner/name)")
	name := flag.String("name", "local-mac-scale", "runner scale set name")
	labels := flag.String("labels", "", "additional comma-separated runner labels")
	work := flag.String("work-dir", "", "Tart and runner provisioner directory")
	configPath := flag.String("config", "", "YAML runner configuration")
	checkConfig := flag.Bool("check-config", false, "validate YAML configuration and exit")
	flag.Parse()
	if *checkConfig && *configPath == "" {
		log.Fatal("-check-config requires -config")
	}
	cfg, err := loadConfig(*configPath, *work)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.Repositories != nil {
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "repo", "name", "labels":
				log.Fatalf("-%s cannot be used when YAML defines repositories", f.Name)
			}
		})
	}
	if *checkConfig {
		fmt.Printf("backend=%s max_concurrent_jobs=%d vcpus=%d memory_mib=%d repositories=%d",
			cfg.Backend, cfg.MaxConcurrentJobs, cfg.Resources.VCPUs, cfg.Resources.MemoryMiB, len(cfg.Repositories))
		if cfg.Backend == "qemu" {
			cpuLimit := "physical-cores"
			if cfg.ResourceLimits.MaxVCPUsPerVM != 0 {
				cpuLimit = strconv.Itoa(cfg.ResourceLimits.MaxVCPUsPerVM)
			}
			fmt.Printf(" max_vcpus_per_vm=%s total_memory_mib=%d scale_sets=%d",
				cpuLimit, cfg.ResourceLimits.MemoryMiB, len(cfg.runnerTargets()))
		}
		fmt.Println()
		return
	}
	if cfg.Repositories == nil && (!repositoryName.MatchString(*repo) || *name == "") {
		log.Fatal("configure repositories in YAML or provide -repo OWNER/REPO")
	}
	if err := cfg.prepare(); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if cfg.Repositories != nil {
		reload := make(chan os.Signal, 1)
		signal.Notify(reload, syscall.SIGHUP)
		defer signal.Stop(reload)
		err := runReloadable(ctx, cfg, reload, func() (config, error) {
			next, err := loadConfig(*configPath, *work)
			if err != nil {
				return config{}, err
			}
			if next.Repositories == nil {
				return config{}, errors.New("repositories must be defined in reloadable configurations")
			}
			if err := next.prepare(); err != nil {
				return config{}, err
			}
			if err := next.checkRepositoryAccess(ctx); err != nil {
				return config{}, err
			}
			return next, nil
		}, listen, 30*time.Second)
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg.Repositories = []repositoryConfig{{Repo: *repo, ScaleSet: *name, Labels: strings.Split(*labels, ",")}}
	pool, err := cfg.joinPool(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.close()
	monitorRepositories(ctx, cfg, &jobAdmission{pool: pool}, nil, listen, 30*time.Second)
}

func (cfg config) ghOutput(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cfg.GHPath, args...)
	env, err := cfg.githubEnvironment()
	if err != nil {
		return "", err
	}
	cmd.Env = env
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (cfg config) privateRepository(ctx context.Context, repo string) (string, error) {
	name, err := cfg.ghOutput(ctx, "api", "--hostname", "github.com", "repos/"+repo, "--jq", `select(.visibility == "private") | .full_name`)
	if err != nil {
		return "", fmt.Errorf("check repository visibility: %w", err)
	}
	if !repositoryName.MatchString(name) {
		return "", fmt.Errorf("%s must be private to run jobs on this host", repo)
	}
	return name, nil
}

func (cfg config) checkPrivate(ctx context.Context, repo string) error {
	name, err := cfg.privateRepository(ctx, repo)
	if err != nil {
		return err
	}
	if !strings.EqualFold(name, repo) {
		return fmt.Errorf("repository moved from %s to %s; reconnecting", repo, name)
	}
	return nil
}

type scaleSetSetup struct {
	repo     string
	client   *scaleset.Client
	desired  *scaleset.RunnerScaleSet
	existing *scaleset.RunnerScaleSet
}

func (cfg config) scaleSetClient(ctx context.Context, repo string) (*scaleset.Client, error) {
	token, err := cfg.ghOutput(ctx, "auth", "token", "--hostname", "github.com")
	if err != nil {
		return nil, fmt.Errorf("read GitHub CLI credentials: %w", err)
	}
	if token == "" {
		return nil, errors.New("GitHub CLI returned an empty token")
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     "https://github.com/" + repo,
		PersonalAccessToken: token,
		SystemInfo:          scaleset.SystemInfo{System: "local-actions-" + cfg.Backend, Version: "1.0", Subsystem: "listener"},
	})
}

func (cfg config) inspectScaleSet(ctx context.Context, repo, name, labels string) (scaleSetSetup, error) {
	canonicalRepo, err := cfg.privateRepository(ctx, repo)
	if err != nil {
		return scaleSetSetup{}, err
	}
	client, err := cfg.scaleSetClient(ctx, canonicalRepo)
	if err != nil {
		return scaleSetSetup{}, err
	}
	desired := &scaleset.RunnerScaleSet{Name: name, RunnerGroupID: 1, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}}
	for label := range strings.SplitSeq(name+","+labels, ",") {
		if label = strings.TrimSpace(label); label != "" {
			desired.Labels = append(desired.Labels, scaleset.Label{Name: label})
		}
	}
	existing, err := client.GetRunnerScaleSet(ctx, desired.RunnerGroupID, name)
	if err != nil {
		return scaleSetSetup{}, fmt.Errorf("lookup scale set: %w", err)
	}
	if err := checkScaleSetLabels(existing, desired); err != nil {
		return scaleSetSetup{}, err
	}
	return scaleSetSetup{canonicalRepo, client, desired, existing}, nil
}

func checkScaleSetLabels(existing, desired *scaleset.RunnerScaleSet) error {
	if existing != nil && !sameLabels(existing.Labels, desired.Labels) {
		return fmt.Errorf("scale set %q already exists with different labels; configure matching labels or choose another name", desired.Name)
	}
	return nil
}

func (cfg config) checkRepositoryAccess(ctx context.Context) error {
	canonical := make(map[string]string, len(cfg.Repositories))
	for _, entry := range cfg.runnerTargets() {
		checkCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		setup, err := cfg.inspectScaleSet(checkCtx, entry.Repo, entry.ScaleSet, strings.Join(entry.Labels, ","))
		cancel()
		if err != nil {
			return fmt.Errorf("preflight for %s: %w", entry.Repo, err)
		}
		key := strings.ToLower(setup.repo)
		if previous, exists := canonical[key]; exists && previous != entry.Repo {
			return fmt.Errorf("configuration resolves to the same repository more than once: %s", setup.repo)
		}
		canonical[key] = entry.Repo
	}
	return nil
}

func listen(ctx context.Context, repo, name, labels string, s *scaler) error {
	cfg := s.config
	startCtx, cancelStart := context.WithTimeout(ctx, scaleSetSessionStartTimeout)
	defer cancelStart()
	setup, err := cfg.inspectScaleSet(startCtx, repo, name, labels)
	if err != nil {
		return err
	}
	set := setup.existing
	if set == nil {
		set, err = setup.client.CreateRunnerScaleSet(startCtx, setup.desired)
		if err != nil {
			return fmt.Errorf("create scale set: %w", err)
		}
	}

	host, err := os.Hostname()
	if err != nil {
		return err
	}
	session, err := setup.client.MessageSessionClient(startCtx, set.ID, host)
	if err != nil {
		return fmt.Errorf("open scale set session: %w", err)
	}
	cancelStart()
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := session.Close(closeCtx); err != nil {
			log.Printf("%s: failed to close GitHub message session: %v", setup.repo, err)
		}
	}()

	sessionCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	s.messages = make(messageAcks)
	if s.setID != set.ID || !strings.EqualFold(s.repo, setup.repo) {
		s.acquiredOffers = nil
	}
	s.repo, s.setID = setup.repo, set.ID
	s.session = session
	s.sessionCtx = sessionCtx
	s.offers = nil
	for _, worker := range s.workers {
		worker.idleSince = time.Time{}
	}
	return s.poll(ctx, name)
}

func (s *scaler) poll(ctx context.Context, name string) error {
	client := &messageClient{Client: s.session, pending: s.messages}
	client.afterFirstPoll = func(ctx context.Context) error {
		if err := s.reloadSessions.readyAfterPoll(ctx); err != nil {
			return err
		}
		log.Printf("%s: listening on scale set %s (backend=%s, id=%d, min=0, max=%d)", s.repo, name, s.config.Backend, s.setID, s.config.MaxConcurrentJobs)
		return nil
	}
	l, err := listener.New(client, listener.Config{ScaleSetID: s.setID, MaxRunners: s.config.MaxConcurrentJobs})
	if err != nil {
		return err
	}
	return l.Run(ctx, s)
}

func sameLabels(a, b []scaleset.Label) bool {
	names := func(labels []scaleset.Label) []string {
		result := make([]string, 0, len(labels))
		for _, label := range labels {
			result = append(result, strings.ToLower(label.Name))
		}
		slices.Sort(result)
		return result
	}
	return slices.Equal(names(a), names(b))
}

type worker struct {
	name        string
	sessionCtx  context.Context
	offerID     jobIdentity
	runID       int64
	assignment  *jobOffer
	acquired    <-chan struct{}
	jitReady    <-chan struct{}
	prepared    bool
	handled     bool
	started     bool
	cancel      context.CancelFunc
	done        <-chan error
	idleSince   time.Time
	finishTimer *time.Timer
}

type jobOffer struct {
	identity      jobIdentity
	workflowRunID int64
	acquire       bool
}

type scaler struct {
	provisioner
	session        listener.Client
	sessionCtx     context.Context
	workers        []*worker
	acquiredOffers map[int64]jobIdentity
	offers         []jobOffer
	messages       messageAcks
	admission      *jobAdmission
	reloadSessions *reloadSessions
	warnedUnknown  bool
}

type provisioner struct {
	repo   string
	config config
	setID  int
	pool   *qemuPool
}

func (s *scaler) Scale(ctx context.Context, message *scaleset.RunnerScaleSetMessage) error {
	if message != nil {
		s.updateOffers(message)
	}
	if err := s.observeWorkers(message); err != nil {
		return err
	}
	for _, worker := range s.workers {
		if worker.prepared && !worker.idleSince.IsZero() && time.Since(worker.idleSince) >= 90*time.Second {
			worker.cancel()
		}
	}
	limit := max(1, s.config.MaxConcurrentJobs)
	if len(s.workers) >= limit {
		return nil
	}
	if len(s.offers) == 0 {
		if message != nil && len(s.workers) == 0 {
			stats := message.Statistics
			if stats != nil && stats.TotalAssignedJobs <= stats.TotalRunningJobs {
				s.warnedUnknown = false
			} else if stats != nil && !s.warnedUnknown {
				log.Printf("%s: GitHub reports assignments without a recoverable request identity; a runner will not be started for counts alone", s.repo)
				s.warnedUnknown = true
			}
		}
		return nil
	}
	if !s.admission.begin() {
		s.offers = nil
		return nil
	}
	defer s.admission.active.Done()
	for len(s.workers) < limit && len(s.offers) > 0 {
		// Recover known assignments before trying to acquire another offer.
		idx := slices.IndexFunc(s.offers, func(offer jobOffer) bool {
			return !offer.acquire && s.canStartOffer(offer)
		})
		if idx == -1 {
			idx = slices.IndexFunc(s.offers, s.canStartOffer)
		}
		if idx == -1 {
			break
		}
		offer := s.offers[idx]
		s.offers = slices.Delete(s.offers, idx, idx+1)
		s.startWorker(ctx, offer)
	}
	return nil
}

func (s *scaler) observeWorkers(message *scaleset.RunnerScaleSetMessage) error {
	// Observe from the end so removing a completed worker leaves earlier indexes valid.
	var result error
	for i := len(s.workers) - 1; i >= 0; i-- {
		result = errors.Join(result, s.observeWorker(s.workers[i], message))
	}
	return result
}

func (s *scaler) observeWorker(w *worker, message *scaleset.RunnerScaleSetMessage) error {
	s.rememberAcquisition(w)
	select {
	case <-w.jitReady:
		// JIT readiness affects VM timeouts, not acknowledgment of the job.
		w.jitReady = nil
		w.prepared = true
	default:
	}
	if message != nil {
		s.observeJobEvents(w, message)
	}
	select {
	case err := <-w.done:
		return s.finishWorker(w, err)
	default:
		return nil
	}
}

func (s *scaler) rememberAcquisition(w *worker) {
	select {
	case <-w.acquired:
		w.acquired = nil
		if !w.handled && w.offerID.requestID > 0 {
			if s.acquiredOffers == nil {
				s.acquiredOffers = make(map[int64]jobIdentity)
			}
			s.acquiredOffers[w.offerID.requestID] = w.offerID
		}
	default:
	}
}

func (s *scaler) finishWorker(w *worker, err error) error {
	// The worker sends its result after reporting any successful acquisition.
	// Recheck now even when an earlier nonblocking read found nothing.
	s.rememberAcquisition(w)
	switch {
	case errors.Is(err, errOfferDeclined) && w.assignment != nil:
		// An assignment can arrive after an available offer. A declined
		// acquisition does not invalidate that explicit assignment.
		s.offers = append(s.offers, *w.assignment)
	case errors.Is(err, errOfferUnavailable) || errors.Is(err, errOfferDeclined):
		s.confirmOffer(w.offerID)
	case !w.handled && (err == nil || errors.Is(err, context.Canceled)):
		// A VM can finish or be stopped after running a different compatible
		// job. Reconnect without acknowledging the original offer.
		err = errOfferUnconfirmed
	case errors.Is(err, errOfferInterrupted) && !w.handled &&
		w.sessionCtx != nil && w.sessionCtx.Err() != nil && s.sessionCtx.Err() == nil &&
		s.admission.pendingContext().Err() == nil && s.hasPendingOffer(w.offerID):
		// The replacement session can receive this offer before it sees the
		// old worker exit. Do not keep polling with that offer held by a
		// worker that never acquired it.
		err = errOfferUnconfirmed
	}
	return s.workerExited(w, err)
}

func (s *scaler) hasPendingOffer(id jobIdentity) bool {
	for _, pending := range s.messages {
		if slices.ContainsFunc(pending, id.matches) {
			return true
		}
	}
	return false
}

func (s *scaler) observeJobEvents(w *worker, message *scaleset.RunnerScaleSetMessage) {
	for _, job := range message.JobStartedMessages {
		if job != nil && job.RunnerName == w.name {
			w.started = true
		}
	}
	for _, job := range message.JobCompletedMessages {
		if job == nil {
			continue
		}
		if job.RunnerName != "" && job.RunnerName == w.name {
			log.Printf("%s: job %s reported %s", s.repo, job.JobID, job.Result)
			if w.finishTimer == nil {
				w.finishTimer = time.AfterFunc(25*time.Second, w.cancel)
			}
			break
		}
		if !w.started && w.offerID.matches(identityOf(job.JobMessageBase)) {
			// This assignment ended without ever starting on this worker.
			w.cancel()
			break
		}
	}
	if stats := message.Statistics; stats != nil && w.prepared {
		if stats.TotalAssignedJobs > 0 || stats.TotalRunningJobs > 0 {
			w.idleSince = time.Time{}
		} else if w.idleSince.IsZero() {
			w.idleSince = time.Now()
		}
	}
}

func (s *scaler) updateOffers(message *scaleset.RunnerScaleSetMessage) {
	finished := make([]jobIdentity, 0, len(message.JobCompletedMessages)+len(message.JobStartedMessages))
	for _, job := range message.JobCompletedMessages {
		if job != nil {
			finished = append(finished, identityOf(job.JobMessageBase))
		}
	}
	for _, job := range message.JobStartedMessages {
		if job != nil {
			finished = append(finished, identityOf(job.JobMessageBase))
		}
	}
	for _, id := range finished {
		s.confirmOffer(s.knownJobIdentity(id))
	}
	if len(message.JobAvailableMessages)+len(message.JobAssignedMessages) == 0 {
		return
	}
	if _, repeated := s.messages[message.MessageID]; repeated {
		return
	}
	if s.messages == nil {
		s.messages = make(messageAcks)
	}
	s.messages[message.MessageID] = nil
	add := func(job scaleset.JobMessageBase, acquire bool) {
		id := identityOf(job)
		// Available offers must carry a numeric ID for AcquireJobs. For an
		// already assigned job, GitHub can send only the opaque job ID.
		if job.WorkflowRunID <= 0 || (id.requestID <= 0 && (acquire || id.jobID == "")) {
			return
		}
		if acquired, ok := s.acquiredOffers[id.requestID]; acquire && ok {
			id = id.withAliases(acquired)
			acquire = false
		}
		id = s.knownJobIdentity(id)
		if slices.ContainsFunc(finished, id.matches) {
			s.confirmOffer(id)
			return
		}
		offer := jobOffer{identity: id, workflowRunID: job.WorkflowRunID, acquire: acquire}
		if w := s.workerFor(id); w != nil {
			w.offerID = w.offerID.withAliases(id)
			offer.identity = w.offerID
			s.offers = mergeRelatedOffers(s.offers, &offer)
			if w.handled {
				s.messages.resolve(offer.identity)
				return
			}
			s.messages.hold(message.MessageID, offer.identity)
			if !offer.acquire {
				w.assignment = &offer
			}
			return
		}
		s.messages.hold(message.MessageID, id)
		idx := slices.IndexFunc(s.offers, func(queued jobOffer) bool {
			return queued.identity.matches(id)
		})
		if idx == -1 {
			s.offers = append(s.offers, offer)
			return
		}
		offer = offer.preferAssignment(s.offers[idx])
		tail := mergeRelatedOffers(s.offers[idx+1:], &offer)
		s.offers[idx] = offer
		s.offers = s.offers[:idx+1+len(tail)]
	}
	for _, job := range message.JobAssignedMessages {
		if job != nil {
			add(job.JobMessageBase, false)
		}
	}
	for _, job := range message.JobAvailableMessages {
		if job != nil {
			add(job.JobMessageBase, true)
		}
	}
}

// A later event can be the first one to carry both identifiers for a job.
func (s *scaler) knownJobIdentity(id jobIdentity) jobIdentity {
	for _, worker := range s.workers {
		if worker.offerID.matches(id) {
			id = id.withAliases(worker.offerID)
		}
	}
	for _, acquired := range s.acquiredOffers {
		if acquired.matches(id) {
			id = id.withAliases(acquired)
		}
	}
	for _, offer := range s.offers {
		if offer.identity.matches(id) {
			id = id.withAliases(offer.identity)
		}
	}
	return id
}

func (s *scaler) confirmOffer(id jobIdentity) {
	s.messages.resolve(id)
	for request, acquired := range s.acquiredOffers {
		if acquired.matches(id) {
			delete(s.acquiredOffers, request)
		}
	}
	for _, worker := range s.workers {
		if worker.offerID.matches(id) {
			worker.offerID = worker.offerID.withAliases(id)
			worker.assignment = nil
			worker.handled = true
		}
	}
	s.offers = slices.DeleteFunc(s.offers, func(offer jobOffer) bool { return offer.identity.matches(id) })
}

func mergeRelatedOffers(queued []jobOffer, offer *jobOffer) []jobOffer {
	return slices.DeleteFunc(queued, func(other jobOffer) bool {
		if !other.identity.matches(offer.identity) {
			return false
		}
		*offer = offer.preferAssignment(other)
		return true
	})
}

func (o jobOffer) preferAssignment(other jobOffer) jobOffer {
	identity := o.identity.withAliases(other.identity)
	if o.acquire && !other.acquire {
		o = other
	}
	o.identity = identity
	return o
}

func (s *scaler) workerFor(id jobIdentity) *worker {
	for _, worker := range s.workers {
		if worker.offerID.matches(id) {
			return worker
		}
	}
	return nil
}

// An assigned job can carry only the opaque ID while its available offer
// carries only the request ID. Until those IDs can be linked or distinguished,
// only one side of that pair can provision a runner for the same workflow run.
func (s *scaler) canStartOffer(offer jobOffer) bool {
	id := offer.identity
	if id.requestID > 0 && id.jobID != "" {
		return true
	}
	for _, worker := range s.workers {
		if worker.runID != offer.workflowRunID {
			continue
		}
		if (id.requestID <= 0 && worker.offerID.jobID == "") ||
			(id.jobID == "" && worker.offerID.requestID <= 0) {
			return false
		}
	}
	if id.requestID <= 0 {
		// If both forms are queued, start the numeric offer first. The
		// opaque assignment can still be used if acquisition is declined.
		return !slices.ContainsFunc(s.offers, func(other jobOffer) bool {
			return other.workflowRunID == offer.workflowRunID && other.identity.jobID == ""
		})
	}
	return true
}

func (s *scaler) startWorker(ctx context.Context, offer jobOffer) {
	name := fmt.Sprintf("%s-scale-%s-%d", s.config.Backend, strings.SplitN(s.repo, "/", 2)[1], time.Now().UnixNano())
	vmCtx, cancel := context.WithCancel(ctx)
	pendingCtx, cancelPending := context.WithCancel(vmCtx)
	stopDrain := context.AfterFunc(s.admission.pendingContext(), cancelPending)
	stopDisconnect := context.AfterFunc(s.sessionCtx, cancelPending)
	done := make(chan error, 1)
	acquired, jitReady := make(chan struct{}), make(chan struct{})
	s.workers = append(s.workers, &worker{name: name, sessionCtx: s.sessionCtx, offerID: offer.identity,
		runID: offer.workflowRunID, cancel: cancel, done: done, acquired: acquired, jitReady: jitReady})
	// Scale still holds an admission while the worker takes its own reference.
	provisioner, session := s.provisioner, s.session
	s.admission.active.Go(func() {
		defer cancelPending()
		defer stopDrain()
		defer stopDisconnect()
		done <- provisioner.runWorker(vmCtx, pendingCtx, name, offer, session, acquired, jitReady)
	})
}

type runnerSlot struct {
	*os.File
	reservation   *os.File
	index         int
	usedSlots     int
	usedMemoryMiB int
}

func (s runnerSlot) Close() error {
	err := s.File.Close()
	if s.reservation != nil {
		err = errors.Join(err, s.reservation.Close())
	}
	return err
}

func waitForRunnerSlot(ctx context.Context, work string, count int) (runnerSlot, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		for index := range count {
			lock, err := openPoolLock(work, slotLockName(index))
			if err != nil {
				return runnerSlot{}, err
			}
			locked, err := tryFlock(lock, syscall.LOCK_EX)
			if locked {
				return runnerSlot{File: lock, index: index}, nil
			}
			lock.Close()
			if err != nil {
				return runnerSlot{}, fmt.Errorf("lock shared runner slot: %w", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return runnerSlot{}, ctx.Err()
}

func (s provisioner) reserveSlot(ctx context.Context, runID int64) (runnerSlot, error) {
	if s.pool == nil {
		return waitForRunnerSlot(ctx, s.config.WorkDir, max(1, s.config.MaxConcurrentJobs))
	}
	return s.pool.reserve(ctx, s.config.Resources, func(reason string) {
		log.Printf("%s: run %d waiting for a QEMU slot: %s (%d MiB requested)", s.repo, runID, reason, s.config.Resources.MemoryMiB)
	})
}

func (s provisioner) runWorker(ctx, pendingCtx context.Context, name string,
	offer jobOffer, session listener.Client, acquired, jitReady chan<- struct{},
) error {
	slot, err := s.reserveSlot(pendingCtx, offer.workflowRunID)
	if err != nil {
		if pendingCtx.Err() != nil {
			return errOfferInterrupted
		}
		return err
	}
	defer slot.Close()
	if err := s.config.checkPrivate(pendingCtx, s.repo); err != nil {
		if pendingCtx.Err() != nil {
			return errOfferInterrupted
		}
		return err
	}
	head, err := s.config.ghOutput(pendingCtx, "api", "--hostname", "github.com",
		fmt.Sprintf("repos/%s/actions/runs/%d", s.repo, offer.workflowRunID), "--jq", ".head_repository.full_name")
	if pendingCtx.Err() != nil {
		return errOfferInterrupted
	}
	if err != nil {
		return fmt.Errorf("check workflow source: %w", err)
	}
	if !strings.EqualFold(head, s.repo) {
		log.Printf("%s: skipping run %d from a different repository", s.repo, offer.workflowRunID)
		return errOfferUnavailable
	}

	// Obtain fresh credentials after a potentially long wait for the shared slot.
	client, err := s.config.scaleSetClient(pendingCtx, s.repo)
	if pendingCtx.Err() != nil {
		return errOfferInterrupted
	}
	if err != nil {
		return err
	}
	jitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if offer.acquire {
		requestID := offer.identity.requestID
		if requestID <= 0 {
			return errors.New("job acquisition requires a positive runner request ID")
		}
		requestIDs, err := session.AcquireJobs(jitCtx, []int64{requestID})
		if err != nil {
			return fmt.Errorf("acquire job: %w", err)
		}
		if !slices.Contains(requestIDs, requestID) {
			return errOfferDeclined
		}
		// Remember the service accepted this exact request even if the
		// registration or VM fails afterwards.
		close(acquired)
	}
	jit, err := client.GenerateJitRunnerConfig(jitCtx, &scaleset.RunnerScaleSetJitRunnerSetting{
		Name: name, WorkFolder: "_work",
	}, s.setID)
	cancel()
	if err != nil {
		s.removeAbortedRunner(client, name)
		return fmt.Errorf("generate JIT configuration: %w", err)
	}
	if jit.EncodedJITConfig == "" {
		s.removeAbortedRunner(client, name)
		return errors.New("GitHub returned an empty JIT configuration")
	}
	close(jitReady)
	log.Printf("%s: provisioning a %s VM for %s", s.repo, s.config.Backend, name)
	if s.pool != nil {
		log.Printf("%s: scale set %d reserved %d vCPUs and %d MiB for %s (slot %d; at reservation: %d/%d VMs, %d/%d MiB)",
			s.repo, s.setID, s.config.Resources.VCPUs, s.config.Resources.MemoryMiB, name, slot.index,
			slot.usedSlots, s.pool.policy.MaxConcurrentJobs, slot.usedMemoryMiB, s.pool.policy.MemoryMiB)
	}
	if err := s.config.runVM(ctx, s.repo, jit.EncodedJITConfig, slot); err != nil {
		s.removeAbortedRunner(client, name)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (cfg config) runVM(ctx context.Context, repo, jit string, slot runnerSlot) error {
	if cfg.Backend == "qemu" {
		return cfg.runQEMU(ctx, jit, slot)
	}
	vmCtx, cancel := context.WithTimeout(ctx, cfg.Tart.VMTimeout)
	defer cancel()
	if err := cfg.checkTartProvisionerCapabilities(vmCtx); err != nil {
		if errors.Is(vmCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("Tart VM exceeded timeout %s while checking provisioner capabilities: %w", cfg.Tart.VMTimeout, vmCtx.Err())
		}
		return err
	}
	// Ignore inherited Bash options and startup files before passing credentials.
	cmd := exec.CommandContext(vmCtx, "/bin/bash", "-p", cfg.tartScript(), "jit-v1", repo)
	env, err := cfg.githubEnvironment()
	if err != nil {
		return err
	}
	cmd.Env = cfg.tartEnvironment(env)
	if cfg.Resources.VCPUs != 0 {
		cmd.Env = append(cmd.Env, fmt.Sprintf("LOCAL_ACTIONS_VCPUS=%d", cfg.Resources.VCPUs),
			fmt.Sprintf("LOCAL_ACTIONS_MEMORY_MIB=%d", cfg.Resources.MemoryMiB))
	}
	// Keep the slot locked while the provisioner cleans up, even if this listener exits.
	cmd.ExtraFiles = []*os.File{slot.File}
	cmd.Stdin = strings.NewReader(jit + "\n")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 15 * time.Second

	err = cmd.Run()
	if errors.Is(vmCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("Tart VM exceeded timeout %s: %w", cfg.Tart.VMTimeout, vmCtx.Err())
	}
	return err
}

func (s provisioner) removeAbortedRunner(client *scaleset.Client, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ref, err := client.GetRunnerByName(ctx, name)
	if err == nil && ref != nil && ref.RunnerScaleSetID == s.setID {
		err = client.RemoveRunner(ctx, int64(ref.ID))
	}
	if err != nil {
		log.Printf("%s: cleanup of aborted runner %s: %v", s.repo, name, err)
	}
}

func (s *scaler) workerExited(w *worker, err error) error {
	if w.finishTimer != nil {
		w.finishTimer.Stop()
	}
	w.cancel()
	s.workers = slices.DeleteFunc(s.workers, func(candidate *worker) bool { return candidate == w })
	if errors.Is(err, errOfferDeclined) || errors.Is(err, errOfferUnavailable) ||
		errors.Is(err, errOfferInterrupted) || errors.Is(err, context.Canceled) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("runner worker failed: %w", err)
	}
	log.Printf("%s: runner VM stopped and deleted", s.repo)
	return nil
}

func (s *scaler) stopWorkers() {
	for _, worker := range s.workers {
		if worker.finishTimer != nil {
			worker.finishTimer.Stop()
		}
		worker.cancel()
	}
	for _, worker := range s.workers {
		<-worker.done
		log.Printf("%s: runner VM shutdown requested", s.repo)
	}
	s.workers = nil
}
