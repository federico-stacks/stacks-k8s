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

// stopAttempts bounds how often the stop is retried after a write that left the verified spec in
// place, such as a status update or an annotation; a spec change refuses at once.
const stopAttempts = 5

// stopRecord is what a capture verified when it stopped the network.
type stopRecord struct {
	Bitcoin api.SnapshotBitcoinTip `json:"bitcoin"`
	Stacks  api.SnapshotStacksTip  `json:"stacks"`
	// Writers maps each archived actor to the image its running Pod used when the network stopped.
	Writers map[string]string `json:"writers"`
	// Confirmed is set once the writers were checked again after the stop. The stop writes the
	// record unconfirmed, so a capture interrupted before that check leaves nothing to export.
	Confirmed bool `json:"confirmed,omitempty"`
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
	if !record.Confirmed {
		return stopRecord{}, errors.New("the capture that stopped this network has not confirmed the images that " +
			"wrote its data: it is still running, or stopped before that check and cannot be exported")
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
// every check made before the wait: participants can join or leave, policies change and images roll
// while capture waits. It returns the network read, whose spec the stop is conditional on, and the
// image each archived actor runs. A refusal leaves the network Paused.
func (c *cluster) verifyBeforeStop(
	ctx context.Context,
	r request,
	participants []api.SnapshotParticipant,
	settled api.SnapshotBitcoinTip,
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
		func() error { return initialPresent(root, members) },
		func() error { return lateConsensus(root, members) },
		func() error { return initialStake(members) },
		func() error { return c.fundedKeysImported(ctx, root) },
		func() error { return c.minersFunded(ctx, root, settled) },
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

// minersFunded requires every frozen miner wallet to be ready with a mature output on a frozen
// Bitcoin node observed at the settled tip. A restore waits for that on the same nodes before it
// generates its first block, and the restored chain cannot mine without it; a late node's wallets
// are not archived.
func (c *cluster) minersFunded(ctx context.Context, root *api.StacksNetwork, settled api.SnapshotBitcoinTip) error {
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
	frozen := map[types.UID]bool{}
	for _, node := range initial.Spec.Nodes {
		frozen[node.UID] = true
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
		node, o := e.Spec.Participant.UID, e.Status.Observation
		if !frozen[node] || !active[string(node)] || o == nil ||
			o.Height != settled.Height || o.Tip != settled.BlockHash {
			continue
		}
		for _, w := range o.Wallets {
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
		return fmt.Errorf("miner wallets %s have no mature output on a ready wallet of an initial Bitcoin node at "+
			"the settled tip; a restore of this chain would wait for one before its first block, so capture once "+
			"each has one", strings.Join(short, ", "))
	}
	return nil
}

// stopIf stops the network and records the capture in one JSON patch that applies only to the
// network verified: the API server refuses it if the network was recreated, its spec changed
// (generation) or it left Paused since. A write that left the spec in place, such as a status update
// or another annotation, is read again and the stop retried, keeping what that write added.
//
// A failed patch may still have applied, its response lost on the way back: the network read again
// decides. Stopped with this capture's own record means the stop took effect; any other outcome is
// reported as read, or as unknown if the network cannot be read.
func (c *cluster) stopIf(ctx context.Context, verified *api.StacksNetwork, record stopRecord) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	current := verified
	for attempt := 1; ; attempt++ {
		if err = c.patchStop(ctx, verified, current, string(value)); err == nil {
			return nil
		}
		now, readErr := c.network(ctx, string(verified.UID), verified.Name)
		switch {
		case readErr != nil:
			return fmt.Errorf("stop the network: %w; reading it again failed (%w), so whether it stopped is "+
				"unknown: check its spec.operation before resuming it or capturing again", err, readErr)
		case now.Spec.Operation == api.NetworkOperationStopped &&
			now.Annotations[captureAnnotation] == string(value):
			return nil
		case now.Generation != verified.Generation || now.Spec.Operation != api.NetworkOperationPaused ||
			attempt == stopAttempts:
			return stopRefused(err, verified, now)
		}
		current = now
	}
}

// stopRefused explains a stop that did not take effect from the network as read after it, so it
// never claims an operation it did not observe.
func stopRefused(err error, verified, now *api.StacksNetwork) error {
	switch {
	case now.Spec.Operation == api.NetworkOperationStopped:
		return fmt.Errorf("stop the network: %w; it was Stopped after capture verified it, but not with this "+
			"capture's record, and Stopped is terminal: capture another network", err)
	case now.Spec.Operation != api.NetworkOperationPaused:
		return fmt.Errorf("stop the network: %w; it changed after capture verified it and is now %s", err,
			now.Spec.Operation)
	case now.Generation != verified.Generation:
		return fmt.Errorf("stop the network: %w; its spec changed after capture verified it and it is still "+
			"Paused: set spec.operation to Running to resume it", err)
	default:
		return fmt.Errorf("stop the network: %w; it kept changing while capture retried the stop and it is "+
			"still Paused: set spec.operation to Running to resume it", err)
	}
}

// patchStop sends one stop patch conditional on the verified spec. The record joins the annotations
// the network had when current was read. Without any, the patch adds the whole map, so it also
// requires that read's resourceVersion: a map added since would otherwise be replaced.
func (c *cluster) patchStop(ctx context.Context, verified, current *api.StacksNetwork, value string) error {
	ops := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": verified.UID},
		{"op": "test", "path": "/metadata/generation", "value": verified.Generation},
		{"op": "test", "path": "/spec/operation", "value": api.NetworkOperationPaused},
		{"op": "replace", "path": "/spec/operation", "value": api.NetworkOperationStopped},
	}
	if current.Annotations == nil {
		ops = append(ops,
			map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": current.ResourceVersion},
			map[string]any{
				"op": "add", "path": "/metadata/annotations", "value": map[string]string{captureAnnotation: value},
			})
	} else {
		ops = append(ops, map[string]any{
			"op": "add", "path": "/metadata/annotations/" + pointerToken(captureAnnotation), "value": value,
		})
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	_, err = c.dynamic.Resource(networkResource).
		Namespace(c.namespace).
		Patch(ctx, verified.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
	return err
}

// pointerToken escapes a JSON pointer reference token (RFC 6901).
func pointerToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// confirmWriters re-reads each archived actor's admitted image once the network is Stopped, and
// confirms the stop record only if none changed. An image admitted between the verification and
// the stop may have rolled its Pod before it stopped, so its writer is unknown: the record is marked
// unverified instead. A resume accepts only a confirmed record, and the export starts only once
// the confirmation is stored.
func (c *cluster) confirmWriters(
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
	checked := record
	if len(changed) == 0 {
		checked.Confirmed = true
		if err := c.recordStop(ctx, root, record, checked); err != nil {
			return fmt.Errorf("confirm the stop record: %w; the network is Stopped and its record unconfirmed, "+
				"so it cannot be exported", err)
		}
		return nil
	}
	sort.Strings(changed)
	checked.Unverified = "actor images changed during the stop: " + strings.Join(changed, ", ")
	refusal := fmt.Errorf("%s; the data may have been written by either image, so capture a network whose "+
		"images stay fixed", checked.Unverified)
	if err := c.recordStop(ctx, root, record, checked); err != nil {
		return fatal{fmt.Errorf("%w; marking the stop record unverified also failed: %w", refusal, err)}
	}
	return fatal{refusal}
}

// recordStop replaces the stop record this capture wrote, and only that one: the patch tests the
// network's identity and the record's exact value. Transient failures are retried.
func (c *cluster) recordStop(ctx context.Context, root *api.StacksNetwork, from, to stopRecord) error {
	was, err := json.Marshal(from)
	if err != nil {
		return err
	}
	now, err := json.Marshal(to)
	if err != nil {
		return err
	}
	key := "/metadata/annotations/" + pointerToken(captureAnnotation)
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": root.UID},
		{"op": "test", "path": key, "value": string(was)},
		{"op": "replace", "path": key, "value": string(now)},
	})
	if err != nil {
		return err
	}
	return poll(ctx, "the stop record update", func() (bool, error) {
		current, err := c.network(ctx, string(root.UID), root.Name)
		if err != nil {
			return false, err
		}
		if current.Annotations[captureAnnotation] != string(was) {
			return false, fatal{errors.New("the stop record changed since this capture wrote it")}
		}
		_, err = c.dynamic.Resource(networkResource).
			Namespace(c.namespace).
			Patch(ctx, root.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
		return err == nil, err
	})
}
