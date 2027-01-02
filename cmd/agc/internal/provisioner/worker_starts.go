package provisioner

import (
	"context"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// workerStarts holds the worker pods this process is creating, or has created and not yet
// seen in the informer cache, so that two listeners of one owner cannot both take its last
// slot. It is soft state: a pod from before a restart is in the cache by the time a
// listener runs. The zero value is ready to use.
type workerStarts struct {
	mu     sync.Mutex
	owners map[client.ObjectKey]*ownerStarts
}

type ownerStarts struct {
	// mu is held across a count, so that counting and claiming a slot are one step.
	mu sync.Mutex
	// created is keyed by pod name, and false until the pod's create has succeeded.
	created map[string]bool
}

func (s *workerStarts) of(owner client.ObjectKey) *ownerStarts {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owners == nil {
		s.owners = map[client.ObjectKey]*ownerStarts{}
	}
	if s.owners[owner] == nil {
		s.owners[owner] = &ownerStarts{created: map[string]bool{}}
	}
	return s.owners[owner]
}

// workerSlot is the outcome of claimWorkerSlot.
type workerSlot struct {
	// active is how many of the owner's workers were running or starting.
	active        int32
	priorityClass string
	// held reports that the ceiling had no room, so no slot was claimed.
	held bool
	// settle ends the claim. The caller calls it once, with whether the pod exists.
	settle func(created bool)
}

// claimWorkerSlot counts target's workers and, where spec's ceiling has room, claims a slot
// for podName.
func (p *Provisioner) claimWorkerSlot(ctx context.Context, target Target, spec *ResolvedSpec, podName string) (workerSlot, error) {
	o := p.starts.of(target.Key())
	o.mu.Lock()
	defer o.mu.Unlock()
	active, err := p.countWorkers(ctx, target, o.created, podName)
	if err != nil {
		return workerSlot{}, err
	}
	slot := workerSlot{active: active, settle: func(bool) {}}
	if slot.priorityClass, slot.held = ceilingCheck(spec, active); slot.held {
		return slot, nil
	}
	o.created[podName] = false
	slot.settle = func(created bool) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if created {
			o.created[podName] = true
			return
		}
		delete(o.created, podName)
	}
	return slot, nil
}

// countWorkers counts target's active pods plus the starts no list shows yet, podName's own
// aside. It reads past the cache only while the cache lacks a pod this process created, and
// drops from starts the pods that no longer need remembering.
func (p *Provisioner) countWorkers(ctx context.Context, target Target, starts map[string]bool, podName string) (int32, error) {
	pods, err := listWorkerPods(ctx, p.Client, target)
	if err != nil {
		return 0, err
	}
	behind := false
	listed := podNames(pods)
	for name, created := range starts {
		if listed[name] {
			delete(starts, name)
		} else if created {
			behind = true
		}
	}
	if behind {
		if pods, err = listWorkerPods(ctx, p.liveReader(), target); err != nil {
			return 0, err
		}
		listed = podNames(pods)
		for name, created := range starts {
			if created && !listed[name] {
				delete(starts, name)
			}
		}
	}
	active := countActive(pods)
	for name := range starts {
		if !listed[name] && name != podName {
			active++
		}
	}
	return active, nil
}

func listWorkerPods(ctx context.Context, r client.Reader, target Target) ([]corev1.Pod, error) {
	var l corev1.PodList
	err := r.List(ctx, &l, client.InNamespace(target.Key().Namespace), client.MatchingLabels(target.PodOwnerLabels()))
	return l.Items, err
}

func podNames(pods []corev1.Pod) map[string]bool {
	names := make(map[string]bool, len(pods))
	for i := range pods {
		names[pods[i].Name] = true
	}
	return names
}
