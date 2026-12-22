package transaction

import (
	"strings"
	"testing"

	"github.com/cylewitruk-stacks/stacks-k8s/libs/stacks/clarity"
)

func TestInvalidSigningInputs(t *testing.T) {
	o := Options{
		Version:           Testnet,
		ChainID:           0x80000000,
		PostConditionMode: Deny,
		PrivateKey:        strings.Repeat("0", 63) + "101",
	}
	address := "ST000000000000000000002AMW42H"
	for _, key := range []string{
		"",
		strings.Repeat("0", 64),
		strings.Repeat("f", 64),
		strings.Repeat("1", 64) + "02",
		"secret",
	} {
		bad := o
		bad.PrivateKey = key
		if _, e := Transfer(bad, address, 1, ""); e == nil {
			t.Fatal("accepted invalid key")
		}
	}
	for _, memo := range []string{strings.Repeat("a", 35), string([]byte{0xff})} {
		if _, e := Transfer(o, address, 1, memo); e == nil {
			t.Fatal("accepted invalid memo")
		}
	}
	for _, v := range []byte{0, 7, 255} {
		if _, e := Deploy(o, "sample", "(ok u1)", v); e == nil {
			t.Fatal("accepted unsupported version")
		}
	}
	if _, e := Call(o, address, "invalid/name", "call", nil); e == nil {
		t.Fatal("accepted invalid contract")
	}
	if _, e := Call(o, address, "sample", "call", []clarity.Value{{Type: 255}}); e == nil {
		t.Fatal("accepted invalid argument")
	}
	for _, field := range []string{"version", "mode"} {
		bad := o
		if field == "version" {
			bad.Version = 1
		} else {
			bad.PostConditionMode = 0
		}
		if _, e := Transfer(bad, address, 1, ""); e == nil {
			t.Fatal("accepted implicit option")
		}
	}
	tx, e := Transfer(o, address, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	tx.Bytes[len(tx.Bytes)-1] ^= 1
	if Valid(tx) {
		t.Fatal("accepted tampered identity")
	}
}

func TestPublicationPayloadForms(t *testing.T) {
	o := Options{
		Version:           Testnet,
		ChainID:           0x80000000,
		PostConditionMode: Deny,
		PrivateKey:        strings.Repeat("0", 63) + "101",
	}
	name, source := "sample", "(ok u1)"
	// Name length 6, then the 4-byte source length 7.
	body := append(append([]byte{6}, name...), 0, 0, 0, 7)
	body = append(body, source...)
	for _, tc := range []struct {
		form    string
		sign    func() (Transaction, error)
		payload []byte
	}{
		// The unversioned form is payload 0x01 with no Clarity version byte.
		{
			"unversioned",
			func() (Transaction, error) { return DeployUnversioned(o, name, source) },
			append([]byte{1}, body...),
		},
		{"versioned", func() (Transaction, error) { return Deploy(o, name, source, 6) }, append([]byte{6, 6}, body...)},
	} {
		tx, e := tc.sign()
		if e != nil {
			t.Fatal(e)
		}
		// The payload ends the transaction, after an empty post-condition list.
		want := append([]byte{0, 0, 0, 0}, tc.payload...)
		if len(tx.Bytes) < len(want) || string(tx.Bytes[len(tx.Bytes)-len(want):]) != string(want) || !Valid(tx) {
			t.Fatalf("%s publication payload: %x", tc.form, tx.Bytes)
		}
	}
	for _, bad := range []struct{ name, source string }{
		{"invalid/name", source},
		{name, ""},
		{name, "(ok \"\u00e9\")"},
		{name, strings.Repeat("a", 131073)},
	} {
		if _, e := DeployUnversioned(o, bad.name, bad.source); e == nil {
			t.Fatalf("accepted invalid unversioned publication %q", bad.name)
		}
	}
}
