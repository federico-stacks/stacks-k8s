package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	bitcoin "github.com/cylewitruk-stacks/stacks-k8s/apis/network/bitcoin/v1alpha2"
	api "github.com/cylewitruk-stacks/stacks-k8s/apis/network/v1alpha2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// captureAnnotation records on a network what its capture verified when it stopped it, in the
// same patch that stops it, so an export that fails afterwards can be resumed: Stopped is terminal.
const captureAnnotation = "snapshot.stacks.org/capture"

// restoredMinerOutputs is the mature coinbase outputs each frozen miner wallet needs before a
// restore generates its refresh block (operators/network/internal/bitcoincontrol, the constant
// of the same name).
const restoredMinerOutputs = 1

// stopRecord is what a capture verified when it stopped the network.
type stopRecord struct {
	Bitcoin api.SnapshotBitcoinTip `json:"bitcoin"`
	Stacks  api.SnapshotStacksTip  `json:"stacks"`
	// Writers maps each archived actor to the image its running Pod used when the network stopped.
	Writers map[string]string `json:"writers"`
	// Unverified says why a writer could not be confirmed after the stop. A resume refuses it.
	Unverified string `json:"unverified,omitempty"`
}

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// checkResumable accepts only a network an earlier capture stopped, with the record it kept.
func checkResumable(root *api.StacksNetwork) (stopRecord, error) {
	var record stopRecord
	switch {
	case root.Spec.Operation != api.NetworkOperationStopped:
		return record, errors.New("resume requires a network an earlier capture stopped; this one is not Stopped")
	case root.Status.GenesisRef == nil || root.Status.GenesisDigest == "":
		return record, errors.New("network has no frozen genesis")
	}
	recorded, ok := root.Annotations[captureAnnotation]
	if !ok {
		return record, errors.New("network was not stopped by a capture: no recorded tips to resume from")
	}
	if err := json.Unmarshal([]byte(recorded), &record); err != nil ||
		!hexHash.MatchString(record.Bitcoin.BlockHash) || !hexHash.MatchString(record.Stacks.BlockHash) ||
		!hexHash.MatchString(record.Stacks.IndexBlockID) || record.Bitcoin.Height <= 0 {
		return stopRecord{}, errors.New("recorded capture tips are invalid")
	}
	if record.Unverified != "" {
		return stopRecord{}, fmt.Errorf("the capture that stopped this network could not confirm the image that "+
			"wrote its data (%s), so it cannot be exported; capture another source", record.Unverified)
	}
	if len(record.Writers) == 0 {
		return stopRecord{}, errors.New("the capture that stopped this network recorded no actor writers, " +
			"so its data cannot be exported; capture another source")
	}
	return record, nil
}

// applyWriters records each archived actor's writer as the image verified when the network
// stopped. An image admitted after the stop never ran on the data.
func (s stopRecord) applyWriters(participants []api.SnapshotParticipant) error {
	var missing []string
	for i := range participants {
		p := &participants[i]
		if p.Archive == nil {
			continue
		}
		image := s.Writers[p.Name]
		if image == "" {
			missing = append(missing, p.Name)
			continue
		}
		p.Archive.Image = image
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("the capture that stopped this network recorded no writer for %s; capture another source",
			strings.Join(missing, ", "))
	}
	return nil
}

// verifyBeforeStop re-reads the paused network and its cohort once the chain is still, and repeats
// every check made before the wait: participants can join, policies change and images roll while
// capture waits. It returns the network read, whose spec the stop is conditional on, and the
// image each archived actor runs. A refusal leaves the network Paused.
func (c *cluster) verifyBeforeStop(
	ctx context.Context,
	r request,
	participants []api.SnapshotParticipant,
) (*api.StacksNetwork, map[string]string, error) {
	root, err := c.network(ctx, r.NetworkUID, r.Network)
	if err != nil {
		return nil, nil, err
	}
	if root.Spec.Operation != api.NetworkOperationPaused || root.Status.Phase != api.NetworkPhasePaused {
		return nil, nil, fatal{errors.New("network left Paused while capture waited for a still chain")}
	}
	members, err := c.cohort(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	current, err := project(members)
	if err != nil {
		return nil, nil, fatal{err}
	}
	if changed := changedParticipants(participants, current); len(changed) > 0 {
		return nil, nil, fatal{fmt.Errorf("participants %s changed while capture waited; capture again",
			strings.Join(changed, ", "))}
	}
	for _, check := range []func() error{
		func() error { return lateConsensus(root, members) },
		func() error { return initialStake(members) },
		func() error { return c.fundedKeysImported(ctx, root) },
		func() error { return c.minersFunded(ctx, root) },
	} {
		if err = check(); err != nil {
			return nil, nil, fatal{err}
		}
	}
	writers, err := runningWriters(members, participants)
	if err != nil {
		return nil, nil, fatal{err}
	}
	return root, writers, nil
}

// changedParticipants names the participants whose projection differs between two reads.
func changedParticipants(before, after []api.SnapshotParticipant) []string {
	index := func(participants []api.SnapshotParticipant) map[string]api.SnapshotParticipant {
		out := map[string]api.SnapshotParticipant{}
		for _, p := range participants {
			out[p.Name] = p
		}
		return out
	}
	was, now := index(before), index(after)
	var changed []string
	for name, p := range was {
		if q, ok := now[name]; !ok || !reflect.DeepEqual(p, q) {
			changed = append(changed, name)
		}
	}
	for name := range now {
		if _, ok := was[name]; !ok {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

// runningWriters returns the image each archived actor runs. The runtime must have rendered the
// admitted policy and its Pod must be ready under it (WorkloadReady requires the Pod to carry the
// runtime's policy digest), so the admitted image is the one writing the data.
func runningWriters(members []member, participants []api.SnapshotParticipant) (map[string]string, error) {
	byName := map[string]*api.StacksNetworkParticipant{}
	for i := range members {
		byName[members[i].participant.Spec.ParticipantName] = &members[i].participant
	}
	writers := map[string]string{}
	var pending []string
	for _, p := range participants {
		if p.Archive == nil {
			continue
		}
		actor := byName[p.Name]
		if actor == nil || actor.Status.Admission == nil || actor.Status.Runtime == nil ||
			actor.Status.Runtime.PolicyDigest != actor.Status.Admission.PolicyDigest ||
			!meta.IsStatusConditionTrue(actor.Status.Conditions, api.ConditionWorkloadReady) {
			pending = append(pending, p.Name)
			continue
		}
		writers[p.Name] = p.Archive.Image
	}
	if len(pending) > 0 {
		sort.Strings(pending)
		return nil, fmt.Errorf("actors %s do not run their admitted policy yet, so the image writing their data "+
			"is unknown; capture once each reports WorkloadReady", strings.Join(pending, ", "))
	}
	return writers, nil
}

// minersFunded requires every frozen miner wallet to be ready with a mature output on a selected
// Bitcoin node. A restore waits for that before it generates its first block, and the restored
// chain cannot mine without it.
func (c *cluster) minersFunded(ctx context.Context, root *api.StacksNetwork) error {
	ref := root.Status.Bitcoin.InitializationRef
	if ref == nil {
		return errors.New("network has no Bitcoin initialization record")
	}
	var initial bitcoin.BitcoinInitialization
	if err := c.get(ctx, initializationResource, ref.Name, &initial); err != nil {
		return err
	}
	if initial.UID != ref.UID {
		return fatal{errors.New("bitcoin initialization identity changed")}
	}
	mature := map[types.UID]int32{}
	active := activeParticipants(root)
	for _, ref := range root.Status.Bitcoin.ExecutionRefs {
		var e bitcoin.BitcoinExecution
		if err := c.get(ctx, executionResource, ref.Name, &e); err != nil {
			return err
		}
		if e.UID != ref.UID {
			return fatal{fmt.Errorf("bitcoin execution %s identity changed", ref.Name)}
		}
		if !active[string(e.Spec.Participant.UID)] || e.Status.Observation == nil {
			continue
		}
		for _, w := range e.Status.Observation.Wallets {
			if w.Ready {
				mature[w.Wallet.UID] = max(mature[w.Wallet.UID], w.MatureOutputs)
			}
		}
	}
	var short []string
	for _, w := range initial.Spec.MinerWallets {
		if mature[w.Wallet.UID] < restoredMinerOutputs {
			short = append(short, w.Wallet.Name)
		}
	}
	if len(short) > 0 {
		sort.Strings(short)
		return fmt.Errorf("miner wallets %s have no mature output on a ready wallet; a restore of this chain "+
			"would wait for one before its first block, so capture once each has one", strings.Join(short, ", "))
	}
	return nil
}

// stopIf stops the network and records the capture in one JSON patch that applies only to the
// network verified: the API server refuses it if the network was recreated, its spec changed
// (generation) or it left Paused since.
func (c *cluster) stopIf(ctx context.Context, verified *api.StacksNetwork, record stopRecord) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	ops := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": verified.UID},
		{"op": "test", "path": "/metadata/generation", "value": verified.Generation},
		{"op": "test", "path": "/spec/operation", "value": api.NetworkOperationPaused},
		{"op": "replace", "path": "/spec/operation", "value": api.NetworkOperationStopped},
	}
	if verified.Annotations == nil {
		ops = append(ops, map[string]any{
			"op": "add", "path": "/metadata/annotations", "value": map[string]string{captureAnnotation: string(value)},
		})
	} else {
		ops = append(ops, map[string]any{
			"op": "add", "path": "/metadata/annotations/" + pointerToken(captureAnnotation), "value": string(value),
		})
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	_, err = c.dynamic.Resource(networkResource).
		Namespace(c.namespace).
		Patch(ctx, verified.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("stop the network: %w; it changed after capture verified it and is still Paused", err)
	}
	return nil
}

// pointerToken escapes a JSON pointer reference token (RFC 6901).
func pointerToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// writersUnchanged re-reads each archived actor's admitted image once the network is Stopped. An
// image admitted between the verification and the stop may have rolled its Pod before it stopped,
// so its writer is unknown: the record is marked unverified, which every later resume refuses.
func (c *cluster) writersUnchanged(
	ctx context.Context,
	root *api.StacksNetwork,
	members []member,
	record stopRecord,
) error {
	var changed []string
	for _, m := range members {
		want, ok := record.Writers[m.participant.Spec.ParticipantName]
		if !ok {
			continue
		}
		var now api.StacksNetworkParticipant
		if err := c.get(ctx, participantResource, m.participant.Name, &now); err != nil {
			return err
		}
		if now.UID != m.participant.UID {
			return fatal{fmt.Errorf("participant %s identity changed", m.participant.Name)}
		}
		if got := actorImage(&now); got != want {
			changed = append(changed, fmt.Sprintf("%s (%s, now %s)", m.participant.Spec.ParticipantName, want, got))
		}
	}
	if len(changed) == 0 {
		return nil
	}
	sort.Strings(changed)
	record.Unverified = "actor images changed during the stop: " + strings.Join(changed, ", ")
	refusal := fmt.Errorf("%s; the data may have been written by either image, so capture a network whose "+
		"images stay fixed", record.Unverified)
	if err := c.recordStop(ctx, root, record); err != nil {
		return fatal{fmt.Errorf("%w; marking the stop record unverified also failed: %w", refusal, err)}
	}
	return fatal{refusal}
}

// recordStop replaces the capture record on a stopped network.
func (c *cluster) recordStop(ctx context.Context, root *api.StacksNetwork, record stopRecord) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": root.UID, "annotations": map[string]string{captureAnnotation: string(value)}},
	})
	if err != nil {
		return err
	}
	_, err = c.dynamic.Resource(networkResource).
		Namespace(c.namespace).
		Patch(ctx, root.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}
