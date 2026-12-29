package service

import (
	"encoding/json"
	"slices"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/function-sdk-go/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	nodePoolActiveState        = "ACTIVE"
	asyncOperationType         = "AsyncOperation"
	lastAsyncOperationType     = "LastAsyncOperation"
	asyncOperationOngoing      = "Ongoing"
	conditionTrue              = "True"
	conditionFalse             = "False"
	conditionTypeReady         = "Ready"
	conditionTypeSynced        = "Synced"
	observedGenerationKey      = "observedGeneration"
	conditionTypeKey           = "type"
	conditionStatusKey         = "status"
	conditionReasonKey         = "reason"
	forProviderSpecSection     = "forProvider"
	atProviderStatusSection    = "atProvider"
	awsNodeGroupStateField     = "status"
	ociNodePoolStateField      = "state"
	ociNodePoolNodesField      = "nodes"
	ociNodeDeletedState        = "DELETED"
	awsNodeGroupSubnetIDsField = "subnetIds"
	eksNodeGroupLabel          = "eks.amazonaws.com/nodegroup"
)

var (
	// Changing any of these makes EKS replace the nodes of the group in place.
	awsNodeGroupRolloutFields = []string{"launchTemplate", "version", "releaseVersion"}
	// EKS can't change these on an existing group, a change creates a replacing NodeGroup.
	awsNodeGroupForceNewFields = []string{"instanceTypes", "capacityType", "amiType", awsNodeGroupSubnetIDsField}
	// OKE applies these to existing nodes only through node cycling, otherwise to new nodes.
	ociNodePoolRolloutFields = []string{"kubernetesVersion", "nodeSourceDetails", "nodeShape", "nodeShapeConfig"}
	// AKS replaces the nodes for these, by an upgrade or through the temporary pool.
	azureNodePoolRolloutFields = []string{"orchestratorVersion", "osSku", "vmSize", "vnetSubnetId", "zones"}
	// GKE replaces the nodes for these, in nodeConfig for the machine type, disk, image and resource labels.
	googleNodePoolRolloutFields = []string{"version", "nodeLocations", "nodeConfig"}
	googleNodePoolExactFields   = []string{"nodeConfig"}
)

type nodePoolRollout struct {
	log logging.Logger
	// fields under spec.forProvider whose change replaces nodes
	fields []string
	// those of fields whose spec value is all generated, so a key gone from one is a change too
	exactFields []string
	// whether removing one of the fields replaces nodes too. Only for resources without late
	// initialization, whose spec holds no fields the provider filled in.
	removals bool
	// status.atProvider field holding the cloud lifecycle state
	stateField string
	// status.atProvider field listing the pool's instances with their stateField, if reported
	nodesField string
	// holds every change, e.g. while a NodeGroup that is being deleted drains its nodes
	busy bool
	// zone pools that still replace nodes, see drainingPools
	draining map[string]bool
}

type nodePoolCandidate struct {
	key string
	// zone pool, <zone>-<pool>
	pool     string
	desired  *unstructured.Unstructured
	observed *unstructured.Unstructured
	// NodeGroups of the same pool that desired replaces, kept until desired has settled
	replaced map[string]replacedNodePool
	// desired has no node yet that could take over from the replaced ones
	awaitingNodes bool
	// the pool should have nodes, but has none. Other pools keep theirs until it gets one.
	lacksNodes bool
	// the pool has no nodes to lose, so its change doesn't wait for other pools
	empty bool
}

type replacedNodePool struct {
	retained *unstructured.Unstructured
	observed *unstructured.Unstructured
}

// apply adds the candidates to objs so that at most one existing pool replaces its nodes at a time.
// A change is released only while no other pool is unsettled; held pools keep their observed values
// for the rollout fields. A pool's own unsettled state doesn't hold its change, so a failed rollout
// can be fixed. New pools are created, and empty ones changed, right away as they don't replace nodes.
func (r nodePoolRollout) apply(objs map[string]client.Object, candidates []nodePoolCandidate) {
	gate := rolloutGate{unsettled: make([]bool, len(candidates)), held: r.busy || r.drainingWithout(candidates)}
	dropReplaced := make([]bool, len(candidates))
	for i, candidate := range candidates {
		gate.unsettled[i], dropReplaced[i] = r.inspect(candidate)
		gate.unsettled[i] = gate.unsettled[i] || r.draining[candidate.pool]
	}
	// The replaced NodeGroups drain their nodes once dropped.
	gate.held = gate.held || slices.Contains(dropReplaced, true)
	for i, candidate := range candidates {
		if dropReplaced[i] {
			r.log.Debug("Dropping replaced node groups", "replacement", candidate.key)
		} else {
			for key, replaced := range candidate.replaced {
				objs[key] = replaced.retained
			}
		}
		r.applyCandidate(objs, candidate, &gate, i)
	}
}

// inspect reports whether the candidate's pool has a rollout in progress or failed, and whether the
// NodeGroups it replaces can be dropped as the replacement has settled.
func (r nodePoolRollout) inspect(candidate nodePoolCandidate) (unsettled, dropReplaced bool) {
	if candidate.observed != nil {
		settled := !candidate.awaitingNodes && r.isSettled(candidate.observed)
		return !settled || candidate.lacksNodes, settled && len(candidate.replaced) > 0
	}
	for _, replaced := range candidate.replaced {
		if !r.isSettled(replaced.observed) {
			return true, false
		}
	}
	return false, false
}

// drainingWithout reports whether a pool that is no longer among the candidates still replaces nodes.
func (r nodePoolRollout) drainingWithout(candidates []nodePoolCandidate) bool {
	for pool := range r.draining {
		if !slices.ContainsFunc(candidates, func(c nodePoolCandidate) bool { return c.pool == pool }) {
			return true
		}
	}
	return false
}

// drainingPools returns the zone pools that still replace nodes: a node is cordoned or being deleted,
// or it belongs to a node group that's not among groups, if given. A node pool resource can report
// its rollout finished, or be gone, before its old nodes are drained.
func drainingPools(nodes []resource.Required, groupLabel string, groups map[string]bool) map[string]bool {
	pools := make(map[string]bool)
	for _, node := range nodes {
		if node.Resource == nil {
			continue
		}
		labels := node.Resource.GetLabels()
		unschedulable, _, _ := unstructured.NestedBool(node.Resource.Object, "spec", "unschedulable")
		group, grouped := labels[groupLabel]
		if unschedulable || node.Resource.GetDeletionTimestamp() != nil || (groups != nil && grouped && !groups[group]) {
			pools[labels[zonePoolAnnotation]] = true
		}
	}
	return pools
}

func (r nodePoolRollout) applyCandidate(objs map[string]client.Object, candidate nodePoolCandidate, gate *rolloutGate, i int) {
	switch {
	case candidate.observed == nil && len(candidate.replaced) == 0:
		objs[candidate.key] = candidate.desired
	case candidate.observed == nil:
		if !candidate.empty && !gate.release(i) {
			r.log.Debug("Holding node group replacement until the previous rollout finishes", "resource", candidate.key)
			return
		}
		r.log.Debug("Replacing node group", "resource", candidate.key)
		objs[candidate.key] = candidate.desired
	default:
		if !r.isApplied(candidate.desired, candidate.observed) {
			if candidate.empty || gate.release(i) {
				r.log.Debug("Rolling out node pool", "resource", candidate.key)
			} else {
				r.log.Debug("Holding node pool update until the previous rollout finishes", "resource", candidate.key)
				r.hold(candidate.desired, candidate.observed)
			}
		}
		objs[candidate.key] = candidate.desired
	}
}

// rolloutGate lets through at most one node replacing change per reconcile.
type rolloutGate struct {
	// by candidate index, whether its pool has a rollout in progress or failed
	unsettled []bool
	// holds every change
	held     bool
	released bool
}

// release reports whether candidate i may take its change. A candidate's own unsettled state doesn't
// hold it, so that a failed rollout can be fixed.
func (g *rolloutGate) release(i int) bool {
	if g.held || g.released {
		return false
	}
	for j, unsettled := range g.unsettled {
		if j != i && unsettled {
			return false
		}
	}
	g.released = true
	return true
}

func (r nodePoolRollout) isApplied(desired, observed *unstructured.Unstructured) bool {
	return fieldsContained(desired, observed, r.fields, forProviderPath, forProviderPath) &&
		fieldsContained(observed, desired, r.exactFields, forProviderPath, forProviderPath) &&
		(!r.removals || !fieldsRemoved(desired, observed, r.fields, forProviderPath, forProviderPath))
}

func (r nodePoolRollout) hold(desired, observed *unstructured.Unstructured) {
	for _, field := range r.exactFields {
		unstructured.RemoveNestedField(desired.Object, append(slices.Clone(forProviderPath), field)...)
	}
	copyFields(desired, observed, r.fields)
}

// isSettled reports whether the provider has finished applying the spec. While an async operation
// runs, upjet keeps returning the old status.atProvider, so the rollout fields there must match spec.
func (r nodePoolRollout) isSettled(observed *unstructured.Unstructured) bool {
	if state := nestedString(observed.Object, "status", atProviderStatusSection, r.stateField); state != "" && state != nodePoolActiveState {
		return false
	}
	if !fieldsContained(observed, observed, r.fields, forProviderPath, atProviderPath) ||
		(r.removals && fieldsRemoved(observed, observed, r.fields, forProviderPath, atProviderPath)) {
		return false
	}
	if !r.nodesSettled(observed) {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(observed.Object, "status", "conditions")
	generation, _, _ := unstructured.NestedFieldNoCopy(observed.Object, "metadata", "generation")
	ready, synced := false, false
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if !ok {
			continue
		}
		status := condition[conditionStatusKey]
		switch condition[conditionTypeKey] {
		case conditionTypeReady:
			ready = status == conditionTrue
		case conditionTypeSynced:
			observedGeneration := toInt64(condition[observedGenerationKey])
			synced = status == conditionTrue && (observedGeneration == 0 || observedGeneration >= toInt64(generation))
		case lastAsyncOperationType:
			if status == conditionFalse {
				return false
			}
		case asyncOperationType:
			if condition[conditionReasonKey] == asyncOperationOngoing {
				return false
			}
		}
	}
	return ready && synced
}

// updating reports whether the provider hasn't yet applied the latest spec of observed. A failed
// apply doesn't count, so that a broken resource doesn't hold the rollouts forever.
func updating(observed *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(observed.Object, "status", "conditions")
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if !ok {
			continue
		}
		switch condition[conditionTypeKey] {
		case conditionTypeSynced:
			if generation := toInt64(condition[observedGenerationKey]); generation != 0 && generation < observed.GetGeneration() {
				return true
			}
		case asyncOperationType:
			if condition[conditionReasonKey] == asyncOperationOngoing {
				return true
			}
		}
	}
	return false
}

// nodesSettled reports whether every instance the provider lists for the pool is active or deleted.
// This shows a node cycle before the old nodes are cordoned.
func (r nodePoolRollout) nodesSettled(observed *unstructured.Unstructured) bool {
	if r.nodesField == "" {
		return true
	}
	nodes, _, _ := unstructured.NestedSlice(observed.Object, "status", atProviderStatusSection, r.nodesField)
	for _, n := range nodes {
		node, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if state := node[r.stateField]; state != nodePoolActiveState && state != ociNodeDeletedState {
			return false
		}
	}
	return true
}

var (
	forProviderPath = []string{"spec", forProviderSpecSection}
	atProviderPath  = []string{"status", atProviderStatusSection}
)

// fieldsContained reports whether the fields set under fromPath in from have the same values under
// toPath in to. Fields only set in to, e.g. late-initialized by the provider, are not a difference.
func fieldsContained(from, to *unstructured.Unstructured, fields, fromPath, toPath []string) bool {
	for _, field := range fields {
		f, found, _ := unstructured.NestedFieldNoCopy(from.Object, append(slices.Clone(fromPath), field)...)
		if !found {
			continue
		}
		t, _, _ := unstructured.NestedFieldNoCopy(to.Object, append(slices.Clone(toPath), field)...)
		if !containsValue(f, t) {
			return false
		}
	}
	return true
}

// fieldsRemoved reports whether a field not set under fromPath in from still has a value under toPath in to.
func fieldsRemoved(from, to *unstructured.Unstructured, fields, fromPath, toPath []string) bool {
	for _, field := range fields {
		if _, found, _ := unstructured.NestedFieldNoCopy(from.Object, append(slices.Clone(fromPath), field)...); found {
			continue
		}
		switch value, _, _ := unstructured.NestedFieldNoCopy(to.Object, append(slices.Clone(toPath), field)...); v := value.(type) {
		case nil:
		case string:
			if v != "" {
				return true
			}
		case []any:
			if len(v) > 0 {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// copyFields sets the spec.forProvider fields of desired that differ from observed to the observed
// values, removing the ones observed doesn't have.
func copyFields(desired, observed *unstructured.Unstructured, fields []string) {
	for _, field := range fields {
		path := append(slices.Clone(forProviderPath), field)
		d, found, _ := unstructured.NestedFieldNoCopy(desired.Object, path...)
		o, observedFound, _ := unstructured.NestedFieldCopy(observed.Object, path...)
		if found && containsValue(d, o) {
			continue
		}
		if !observedFound {
			unstructured.RemoveNestedField(desired.Object, path...)
			continue
		}
		_ = unstructured.SetNestedField(desired.Object, o, path...)
	}
}

// containsValue reports whether every field set in desired has the same value in observed.
func containsValue(desired, observed any) bool {
	switch d := desired.(type) {
	case map[string]any:
		o, ok := observed.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range d {
			if !containsValue(value, o[key]) {
				return false
			}
		}
		return true
	case []any:
		o, ok := observed.([]any)
		if !ok || len(o) != len(d) {
			return false
		}
		for i := range d {
			if !containsValue(d[i], o[i]) {
				return false
			}
		}
		return true
	default:
		// observed numbers are float64 while generated ones may be int64
		dj, err1 := json.Marshal(desired)
		oj, err2 := json.Marshal(observed)
		return err1 == nil && err2 == nil && string(dj) == string(oj)
	}
}

func toInt64(value any) int64 {
	switch v := value.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	}
	return 0
}
