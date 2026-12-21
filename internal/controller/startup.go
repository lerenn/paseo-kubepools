package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

type controllerConfig struct {
	DockerStateFleet            bool              `json:"dockerStateFleet"`
	DockerStateStorageClass     string            `json:"dockerStateStorageClass,omitempty"`
	DockerStateStorageSize      string            `json:"dockerStateStorageSize,omitempty"`
	DockerStateEphemeralRequest string            `json:"dockerStateEphemeralRequest,omitempty"`
	FirecrackerJobResource      string            `json:"firecrackerJobResource,omitempty"`
	FirecrackerJobNodeSelector  map[string]string `json:"firecrackerJobNodeSelector,omitempty"`

	WarmCompatibility *struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"warmCompatibility"`
	DirectExecImage string                     `json:"directExecImage"`
	AllowDirect     bool                       `json:"allowDirect"`
	Principals      map[string]Principal       `json:"principals"`
	Profiles        map[string]json.RawMessage `json:"profiles"`
}

type profileLoader func(raw map[string]json.RawMessage, owner leadership.Metadata, releaseRevision string) (map[string]controllerProfile, uint32, error)

func runController(ctx context.Context, load profileLoader, logError func(error)) error {
	source, err := os.ReadFile(os.Getenv("CONTROLLER_CONFIG"))
	if err != nil {
		return err
	}
	var config controllerConfig
	if err := json.Unmarshal(source, &config); err != nil {
		return err
	}
	namespace, service := os.Getenv("SANDBOX_NAMESPACE"), os.Getenv("CONTROLLER_SERVICE")
	if namespace == "" || service == "" {
		return errors.New("sandbox namespace and controller Service name are required")
	}
	client, err := leadership.InCluster(namespace)
	if err != nil {
		return err
	}
	opener, err := execstream.InCluster(namespace)
	if err != nil {
		return err
	}
	owner, err := client.Service(ctx, service)
	if err != nil {
		return err
	}
	releaseRevision := os.Getenv("PASEO_SANDBOX_POD_REVISION")
	var warmPreviousRevision string
	if approved := config.WarmCompatibility; approved != nil {
		if !tokenHash.MatchString(approved.From) || !tokenHash.MatchString(approved.To) || approved.From == approved.To {
			return errors.New("warmCompatibility requires two distinct runtime revision hashes")
		}
		if approved.To == releaseRevision {
			warmPreviousRevision = approved.From
		}
	}
	cutoff, err := drainGrace(os.Getenv("CONTROLLER_DRAIN_DEADLINE_MS"))
	if err != nil {
		return err
	}
	if os.Getenv("CONTROLLER_DRAIN_DEADLINE_MS") == "" {
		cutoff = 0
	}
	hasLeadership := os.Getenv("CONTROLLER_LEADERSHIP_ENABLED") == "true"
	if releaseRevision != "" && !hasLeadership {
		return errors.New("sandbox release replacement requires controller leadership")
	}
	if err := config.validateStorage(hasLeadership); err != nil {
		return err
	}
	profiles, gid, err := load(config.Profiles, owner, releaseRevision)
	if err != nil {
		return err
	}
	for name, principal := range config.Principals {
		for _, granted := range principal.Profiles {
			if _, ok := profiles[granted]; !ok {
				return fmt.Errorf("principal %q grants an unknown profile", name)
			}
		}
		for _, editable := range principal.MountEditors {
			if len(profiles[editable].optional) == 0 {
				return fmt.Errorf("principal %q grants mount editing for a profile without approved mounts", name)
			}
		}
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	mode, err := sessionstorage.MountSyncMode(string(mountinfo), sessionstorage.Root, os.Getenv("SESSION_STORAGE_NFS_SYNC_EXPORT") == "true")
	if err != nil {
		return err
	}
	store, err := sessionstorage.Open(sessionstorage.Root, sessionstorage.ControllerUID, gid, mode)
	if err != nil {
		return err
	}
	if logError == nil {
		logError = func(error) {}
	}
	c := &Controller{
		dockerState: dockerStorage{class: config.DockerStateStorageClass, size: config.DockerStateStorageSize, scratch: config.DockerStateEphemeralRequest, fleet: config.DockerStateFleet, owner: owner.UID, client: client},
		client:      client, store: store, opener: opener, directExecImage: config.DirectExecImage, principals: config.Principals, profiles: profiles,
		logError: logError, releaseRevision: releaseRevision, warmPreviousRevision: warmPreviousRevision, activity: make(map[string]activityEntry),
		crashes: newCrashTracker(time.Now), replacements: newReplacementQueue(store),
		mounts: mountSelections{client: client, name: os.Getenv("MOUNT_SELECTIONS_CONFIG_MAP")},
	}
	fence, err := newWriterFence(os.Getenv("SESSION_WRITER_FENCE_URL"), os.Getenv("SESSION_WRITER_FENCE_TOKEN_FILE"), os.Getenv("SESSION_WRITER_FENCE_CA_FILE"))
	if err != nil {
		return err
	}
	c.writers = writerManager{serviceName: service, serviceUID: owner.UID, client: client, slots: store, fence: fence, locks: &c.locks, transition: c.transition}
	c.warm = &warmPool{client: client, create: c.createWithSlot, report: c.reportPod, controller: c, started: time.Now(), inventory: make(map[string]*warmInventory)}
	prepare := func() error {
		if err := store.Initialize(); err != nil {
			return err
		}
		return c.mounts.reload(ctx)
	}
	var runtime *leadership.Runtime
	healthAddress := ""
	if hasLeadership {
		healthAddress = ":8080"
		runtime, err = leadership.New(leadership.Config{
			Client: client, LeaseName: service, PodName: os.Getenv("POD_NAME"), PodUID: os.Getenv("POD_UID"),
			EnableDrainRecords: true, ControllerDrainDeadline: cutoff, PrepareToLead: prepare, LogError: logError,
		})
		if err != nil {
			return err
		}
		c.leader = runtime
		c.writers.draining = runtime.WorkspaceDraining
	}
	handler, err := New(config.Principals, config.AllowDirect, c.leader, c)
	if err != nil {
		return err
	}
	handler, err = configureManual(handler, c, os.Getenv("MANUAL_PARKING"), os.Getenv("PARKING_BACKEND_ORIGIN"), os.Getenv("PARKING_BACKEND_TLS_DIR"))
	if err != nil {
		return err
	}
	server, err := NewServer(":8443", healthAddress, handler, "/tls", os.Getenv("GATEWAY_CLIENT_CA_FILE"))
	if err != nil {
		return err
	}
	if os.Getenv("CONTROLLER_FIRECRACKER_JOBS_ENABLED") == "true" {
		server.enableFirecracker(firecrackerAPI{controller: c, client: client, resource: config.FirecrackerJobResource, selector: config.FirecrackerJobNodeSelector})
	}
	grace, err := drainGrace(os.Getenv("CONTROLLER_DRAIN_GRACE_MS"))
	if err != nil {
		return err
	}
	if !hasLeadership {
		if err := prepare(); err != nil {
			return err
		}
	}
	running, cancel := context.WithCancel(context.Background())
	defer cancel()
	maintenance, stopMaintenance := context.WithCancel(running)
	defer stopMaintenance()
	if runtime != nil {
		go runtime.Run(running)
	}
	c.startMaintenance(maintenance)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(running, logError) }()
	select {
	case <-ctx.Done():
	case err = <-serverDone:
	}
	stopMaintenance()
	var leadershipStopped <-chan struct{}
	if runtime != nil {
		leadershipStopped = runtime.Stop()
	}
	deadline, end := context.WithTimeout(context.Background(), grace)
	defer end()
	if runtime != nil {
		go func() {
			select {
			case <-runtime.DrainCutoff():
				end()
			case <-deadline.Done():
			}
		}()
	}
	serverErr := server.Drain(deadline)
	if leadershipStopped != nil {
		select {
		case <-leadershipStopped:
		case <-deadline.Done():
			serverErr = errors.Join(serverErr, deadline.Err())
		}
	}
	return errors.Join(err, serverErr)
}

func drainGrace(value string) (time.Duration, error) {
	if value == "" {
		return 25 * time.Second, nil
	}
	milliseconds, err := strconv.Atoi(value)
	if err != nil || milliseconds < 0 || milliseconds > 3_540_000 {
		return 0, errors.New("drain grace must be an integer between 0 and 3540000 milliseconds")
	}
	return time.Duration(milliseconds) * time.Millisecond, nil
}
