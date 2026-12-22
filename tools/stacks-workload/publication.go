package main

import "fmt"

// publicationForm records whether a deployment pins its Clarity version.
type publicationForm string

const (
	publicationVersioned   publicationForm = "versioned"
	publicationUnversioned publicationForm = "unversioned"
)

// publication is the deployment form selected for the node's active epoch.
type publication struct {
	// Epoch names the active epoch as Core does, such as "Epoch41".
	Epoch string
	Form  publicationForm
	// ClarityVersion is the effective version: the pinned one, or the epoch default.
	ClarityVersion byte
}

// versionedMaximum maps each epoch accepting a pinned Clarity version to the newest one
// Core accepts there, its default. Core rejects every pin before epoch 2.1 (static block
// validation) and from epoch 4.1; other epochs are unsupported here.
var versionedMaximum = map[string]byte{
	"Epoch21": 2, "Epoch22": 2, "Epoch23": 2, "Epoch24": 2, "Epoch25": 2,
	"Epoch30": 3, "Epoch31": 3, "Epoch32": 3, "Epoch33": 4, "Epoch34": 5,
	"Epoch40": 6,
}

// unversionedDefaults maps each epoch accepting only unversioned publications to the
// Clarity version Core compiles them with.
var unversionedDefaults = map[string]byte{"Epoch41": 7}

// resolvePublication selects the publication accepted in epoch; requested is nil when
// clarityVersion was omitted. From epoch 2.1 through 4.0 it pins the requested version
// (defaultClarityVersion when omitted), which must not exceed the epoch's maximum. From
// 4.1 it publishes unversioned and rejects any explicit version. Every rejection is one
// Core would otherwise make after submission.
func resolvePublication(epoch string, requested *byte) (publication, error) {
	if maximum, ok := versionedMaximum[epoch]; ok {
		version := defaultClarityVersion
		if requested != nil {
			version = *requested
		}
		if version > maximum {
			return publication{}, fmt.Errorf(
				"clarity %d is newer than %s supports: Core accepts up to Clarity %d; set clarityVersion",
				version, epoch, maximum,
			)
		}
		return publication{Epoch: epoch, Form: publicationVersioned, ClarityVersion: version}, nil
	}
	if version, ok := unversionedDefaults[epoch]; ok {
		if requested != nil {
			return publication{}, fmt.Errorf(
				"clarityVersion %d cannot be pinned in %s: Core accepts only unversioned publications, "+
					"compiled as Clarity %d; omit clarityVersion",
				*requested, epoch, version,
			)
		}
		return publication{Epoch: epoch, Form: publicationUnversioned, ClarityVersion: version}, nil
	}
	return publication{}, fmt.Errorf("unsupported active epoch %q for contract publication", epoch)
}
