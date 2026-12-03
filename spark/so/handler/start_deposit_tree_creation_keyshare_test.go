package handler

import (
	"context"
	"encoding/hex"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightsparkdev/spark"
	"github.com/lightsparkdev/spark/common"
	"github.com/lightsparkdev/spark/common/btcnetwork"
	"github.com/lightsparkdev/spark/common/keys"
	pb "github.com/lightsparkdev/spark/proto/spark"
	"github.com/lightsparkdev/spark/so"
	"github.com/lightsparkdev/spark/so/db"
	"github.com/lightsparkdev/spark/so/ent"
	"github.com/lightsparkdev/spark/so/ent/depositaddress"
	st "github.com/lightsparkdev/spark/so/ent/schema/schematype"
)

// keyshareGuardFixture is one express deposit on regtest: a confirmed UTXO paying a deposit address,
// and the matching claim requests. Each test decides what the deposit address and its keyshare look
// like when a claim arrives, because that is what decides whether the paid output can back a leaf.
// Every assertion here is about a rejection that happens before any signature is produced, so no
// FROST stubs are needed.
type keyshareGuardFixture struct {
	t              *testing.T
	ctx            context.Context
	cfg            *so.Config
	handler        *DepositHandler
	db             *ent.Client
	ownerIdentity  keys.Private
	ownerSigning   keys.Private
	keyshare       *ent.SigningKeyshare
	depositAddress *ent.DepositAddress
	address        string
	depositScript  []byte
	verifyingKey   keys.Public
	request        func() *pb.StartDepositTreeCreationRequest
}

func newKeyshareGuardFixture(t *testing.T, seed [32]byte) *keyshareGuardFixture {
	t.Helper()

	ctx, _ := db.ConnectToTestPostgres(t)
	cfg := setUpTestConfigWithRegtestNoAuthz(t)
	dbTx, err := ent.GetDbFromContext(ctx)
	require.NoError(t, err)

	rng := rand.NewChaCha8(seed)
	ownerIdentityKey := keys.MustGeneratePrivateKeyFromRand(rng)
	ownerSigningKey := keys.MustGeneratePrivateKeyFromRand(rng)
	keyshare := createTestSigningKeyshare(t, ctx, rng, dbTx)
	combinedKey := keyshare.PublicKey.Add(ownerSigningKey.Public())

	depositScript, err := common.P2TRScriptFromPubKey(combinedKey)
	require.NoError(t, err)
	depositTx := newTestTx(depositTestSourceValue, 0, nil, depositScript)
	depositAddressString, err := common.P2TRAddressFromPublicKey(combinedKey, btcnetwork.Regtest)
	require.NoError(t, err)

	createdDepositAddress, err := dbTx.DepositAddress.Create().
		SetAddress(depositAddressString).
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetOwnerSigningPubkey(ownerSigningKey.Public()).
		SetSigningKeyshare(keyshare).
		SetNetwork(btcnetwork.Regtest).
		SetIsStatic(false).
		Save(ctx)
	require.NoError(t, err)

	registerDepositTx(t, ctx, dbTx, depositTx, depositScript, createdDepositAddress)

	fixture := &keyshareGuardFixture{
		t:              t,
		ctx:            ctx,
		cfg:            cfg,
		handler:        NewDepositHandler(cfg),
		db:             dbTx,
		ownerIdentity:  ownerIdentityKey,
		ownerSigning:   ownerSigningKey,
		keyshare:       keyshare,
		depositAddress: createdDepositAddress,
		address:        depositAddressString,
		depositScript:  depositScript,
		verifyingKey:   combinedKey,
	}
	fixture.request = func() *pb.StartDepositTreeCreationRequest {
		return fixture.requestFor(depositTx)
	}
	return fixture
}

func registerDepositTx(t *testing.T, ctx context.Context, dbTx *ent.Client, tx *wire.MsgTx, script []byte, depositAddress *ent.DepositAddress) {
	t.Helper()
	txidBytes, err := hex.DecodeString(tx.TxHash().String())
	require.NoError(t, err)
	_, err = dbTx.Utxo.Create().
		SetNetwork(btcnetwork.Regtest).
		SetTxid(txidBytes).
		SetVout(0).
		SetBlockHeight(100).
		SetAmount(uint64(depositTestSourceValue)).
		SetPkScript(script).
		SetDepositAddress(depositAddress).
		SetAvailabilityConfirmedAt(time.Now()).
		Save(ctx)
	require.NoError(t, err)
}

// requestFor is the claim a client would send for an output paying the fixture deposit address.
func (f *keyshareGuardFixture) requestFor(depositTx *wire.MsgTx) *pb.StartDepositTreeCreationRequest {
	depositTxHash := depositTx.TxHash()
	rootTxTemplate := newTestTx(depositTestSourceValue, spark.ZeroSequence, &depositTxHash, f.depositScript)
	rootTxTemplate.AddTxOut(common.EphemeralAnchorOutput())
	rootTxRaw := serializeTx(f.t, rootTxTemplate)
	rootTx := mustTx(f.t, rootTxRaw)
	depositVariant := &depositData{
		depositTx:  depositTx,
		cpfpRootTx: rootTx,
		signingKey: f.ownerSigning,
	}
	return &pb.StartDepositTreeCreationRequest{
		IdentityPublicKey: f.ownerIdentity.Public().Serialize(),
		OnChainUtxo: &pb.UTXO{
			RawTx:   serializeTx(f.t, depositTx),
			Vout:    0,
			Txid:    []byte(depositTx.TxID()),
			Network: pb.Network_REGTEST,
		},
		RootTxSigningJob: &pb.SigningJob{
			RawTx:                  rootTxRaw,
			SigningPublicKey:       f.ownerSigning.Public().Serialize(),
			SigningNonceCommitment: createTestSigningCommitment(rand.NewChaCha8([32]byte{9})),
		},
		RefundTxSigningJob: &pb.SigningJob{
			RawTx:                  serializeTx(f.t, makeClientCpfpTxForDeposit(f.t, depositVariant, f.ownerSigning.Public())),
			SigningPublicKey:       f.ownerSigning.Public().Serialize(),
			SigningNonceCommitment: createTestSigningCommitment(rand.NewChaCha8([32]byte{9})),
		},
		DirectFromCpfpRefundTxSigningJob: &pb.SigningJob{
			RawTx:                  serializeTx(f.t, makeClientDirectFromCpfpTxForDeposit(f.t, depositVariant, f.ownerSigning.Public())),
			SigningPublicKey:       f.ownerSigning.Public().Serialize(),
			SigningNonceCommitment: createTestSigningCommitment(rand.NewChaCha8([32]byte{9})),
		},
	}
}

// newDepositTx is a second on-chain output paying the fixture deposit address: a distinct txid,
// registered as confirmed the way the chain watcher would.
func (f *keyshareGuardFixture) newDepositTx(marker byte) *wire.MsgTx {
	prev := chainhash.Hash{}
	prev[0] = marker
	tx := newTestTx(depositTestSourceValue, 0, &prev, f.depositScript)
	registerDepositTx(f.t, f.ctx, f.db, tx, f.depositScript, f.depositAddress)
	return tx
}

// reloadDepositAddress reads the address the way the handlers do, with the edges the claim reads.
func (f *keyshareGuardFixture) reloadDepositAddress() *ent.DepositAddress {
	address, err := f.db.DepositAddress.Query().
		Where(depositaddress.ID(f.depositAddress.ID)).
		WithSigningKeyshare().
		WithTree().
		Only(f.ctx)
	require.NoError(f.t, err)
	return address
}

// finalizeRequest is the same claim as the FinalizeDepositTreeCreation call the shipping SDKs make.
func (f *keyshareGuardFixture) finalizeRequest() *pb.FinalizeDepositTreeCreationRequest {
	start := f.request()
	userJob := func(job *pb.SigningJob) *pb.UserSignedTxSigningJob {
		return &pb.UserSignedTxSigningJob{
			SigningPublicKey:       job.GetSigningPublicKey(),
			RawTx:                  job.GetRawTx(),
			SigningNonceCommitment: job.GetSigningNonceCommitment(),
		}
	}
	return &pb.FinalizeDepositTreeCreationRequest{
		IdentityPublicKey:                start.GetIdentityPublicKey(),
		OnChainUtxo:                      start.GetOnChainUtxo(),
		RootTxSigningJob:                 userJob(start.GetRootTxSigningJob()),
		RefundTxSigningJob:               userJob(start.GetRefundTxSigningJob()),
		DirectFromCpfpRefundTxSigningJob: userJob(start.GetDirectFromCpfpRefundTxSigningJob()),
	}
}

func (f *keyshareGuardFixture) paidOutpoint(depositTx *wire.MsgTx) (st.TxID, int16) {
	return st.NewTxID(depositTx.TxHash()), 0
}

// newTree creates a tree rooted at the given outpoint. linkedTo is the deposit address the tree was
// claimed from, when there is one.
func (f *keyshareGuardFixture) newTree(baseTxid st.TxID, vout int16, linkedTo *ent.DepositAddress) *ent.Tree {
	create := f.db.Tree.Create().
		SetOwnerIdentityPubkey(f.ownerIdentity.Public()).
		SetNetwork(btcnetwork.Regtest).
		SetStatus(st.TreeStatusAvailable).
		SetBaseTxid(baseTxid).
		SetVout(vout)
	if linkedTo != nil {
		create = create.SetDepositAddress(linkedTo)
	}
	tree, err := create.Save(f.ctx)
	require.NoError(f.t, err)
	return tree
}

// addNodeSigningWithFixtureKey adds a tree node that signs with the fixture keyshare, in the given
// tree: the state a split-child deposit address arrives in, where the key is already a leaf's key.
func (f *keyshareGuardFixture) addNodeSigningWithFixtureKey(tree *ent.Tree, rootTx *wire.MsgTx) {
	rawTx := serializeTx(f.t, rootTx)
	_, err := f.db.TreeNode.Create().
		SetCreateTime(time.Now()).
		SetTree(tree).
		SetNetwork(btcnetwork.Regtest).
		SetStatus(st.TreeNodeStatusAvailable).
		SetOwnerIdentityPubkey(f.ownerIdentity.Public()).
		SetOwnerSigningPubkey(f.ownerSigning.Public()).
		SetValue(depositTestSourceValue).
		SetVerifyingPubkey(f.verifyingKey).
		SetSigningKeyshare(f.keyshare).
		SetRawTx(rawTx).
		SetRawRefundTx(rawTx).
		SetDirectTx(rawTx).
		SetDirectRefundTx(rawTx).
		SetDirectFromCpfpRefundTx(rawTx).
		SetVout(0).
		Save(f.ctx)
	require.NoError(f.t, err)
}

func (f *keyshareGuardFixture) claim(req *pb.StartDepositTreeCreationRequest) (*pb.StartDepositTreeCreationResponse, error) {
	return f.handler.StartDepositTreeCreation(f.ctx, f.cfg, req)
}

func mustTx(t *testing.T, rawTx []byte) *wire.MsgTx {
	t.Helper()
	tx, err := common.TxFromRawTxBytes(rawTx)
	require.NoError(t, err)
	return tx
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// The guard itself: only another tree counts. The deposit's own root leaf signs with the same
// keyshare, and a replay of the claim that created it must not be told its key is in use.
func TestEnsureDepositAddressClaimableOnlyCountsOtherTrees(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{11})
	depositTx := mustTx(t, fixture.request().GetOnChainUtxo().GetRawTx())
	baseTxid, vout := fixture.paidOutpoint(depositTx)

	check := func() error {
		return ensureDepositAddressClaimable(fixture.ctx, fixture.db, btcnetwork.Regtest, fixture.reloadDepositAddress(),
			fixture.address, baseTxid, vout)
	}

	// A fresh deposit address: nothing signs with its key yet.
	require.NoError(t, check())

	// Its own root leaf, at this very outpoint: the normal case, and a replay must pass.
	fixture.addNodeSigningWithFixtureKey(fixture.newTree(baseTxid, vout, fixture.depositAddress),
		mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))
	require.NoError(t, check())

	// A leaf of another tree now shares the key. The claim of this outpoint is a replay of the one
	// that made the fixture tree, so it reads as a duplicate, not as an unclaimable deposit.
	otherTree := fixture.newTree(st.NewRandomTxIDForTesting(t), 7, nil)
	fixture.addNodeSigningWithFixtureKey(otherTree, mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))
	err := check()
	require.Error(t, err)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.ErrorContains(t, err, "already roots a tree spending this UTXO")
}

// A deposit address can carry the key of a leaf that already exists: split children are persisted
// with the key of an existing node. Claiming it would put a second UTXO behind a key that already
// backs a leaf, and the next transfer of either one re-blinds that key, stranding the other UTXO.
// That is how a mainnet deposit became unclaimable.
func TestStartDepositTreeCreationRejectsKeyshareAlreadySigningALeaf(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{12})
	otherTree := fixture.newTree(st.NewRandomTxIDForTesting(t), 3, nil)
	fixture.addNodeSigningWithFixtureKey(otherTree, mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))

	resp, err := fixture.claim(fixture.request())
	require.Nil(t, resp)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "already has a leaf signing with this key")
	require.ErrorContains(t, err, "this UTXO backs no leaf")

	// Nothing was created for the paid outpoint.
	trees, err := fixture.db.Tree.Query().All(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, trees, 1)
	require.Equal(t, otherTree.ID, trees[0].ID)
}

// A second payment to an address that already roots a tree, with the key unchanged, is the same
// money problem: the new output backs nothing. It must not be reported as a duplicate claim, because
// a client or an operator that believes "already claimed" will leave the output stranded.
func TestStartDepositTreeCreationRejectsSecondUTXOOnAClaimedAddress(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{13})

	firstTx := mustTx(t, fixture.request().GetOnChainUtxo().GetRawTx())
	firstBase, firstVout := fixture.paidOutpoint(firstTx)
	claimedTree := fixture.newTree(firstBase, firstVout, fixture.depositAddress)
	fixture.addNodeSigningWithFixtureKey(claimedTree, mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))

	// A new on-chain output paying the same address.
	secondTx := fixture.newDepositTx(1)

	resp, err := fixture.claim(fixture.requestFor(secondTx))
	require.Nil(t, resp)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "this UTXO backs no leaf")
	require.NotContains(t, errorText(err), "already roots a tree spending this UTXO")

	trees, err := fixture.db.Tree.Query().All(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, trees, 1)
	require.Equal(t, claimedTree.ID, trees[0].ID)
}

// A deposit whose root leaf was transferred has a re-blinded keyshare, so its address no longer
// matches its key. Replaying the claim that created that tree is a duplicate; the wording must not
// suggest the deposit still needs claiming.
func TestStartDepositTreeCreationReplayAfterKeyshareReblindIsDuplicate(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{14})

	depositTx := mustTx(t, fixture.request().GetOnChainUtxo().GetRawTx())
	baseTxid, vout := fixture.paidOutpoint(depositTx)
	claimedTree := fixture.newTree(baseTxid, vout, fixture.depositAddress)

	_, err := fixture.keyshare.Update().
		SetPublicKey(keys.MustGeneratePrivateKeyFromRand(rand.NewChaCha8([32]byte{15})).Public()).
		Save(fixture.ctx)
	require.NoError(t, err)

	resp, err := fixture.claim(fixture.request())
	require.Nil(t, resp)
	require.Error(t, err)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.ErrorContains(t, err, "already roots a tree spending this UTXO")

	trees, err := fixture.db.Tree.Query().All(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, trees, 1)
	require.Equal(t, claimedTree.ID, trees[0].ID)
}

// The path the shipping SDKs actually call is FinalizeDepositTreeCreation, whose validation is
// loadAndValidateDepositAddress. The guard has to be there, not only on StartDepositTreeCreation.
func TestLoadAndValidateDepositAddressRejectsKeyshareAlreadySigningALeaf(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{16})
	otherTree := fixture.newTree(st.NewRandomTxIDForTesting(t), 4, nil)
	fixture.addNodeSigningWithFixtureKey(otherTree, mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))

	_, _, _, _, err := loadAndValidateDepositAddress(
		fixture.ctx,
		btcnetwork.Regtest,
		fixture.finalizeRequest(),
		fixture.ownerIdentity.Public(),
		false,
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "already has a leaf signing with this key")
}

// A replay of the claim this outpoint already made must not be refused for its key: the tree it
// roots is excluded from the check.
func TestLoadAndValidateDepositAddressDoesNotRefuseItsOwnClaim(t *testing.T) {
	fixture := newKeyshareGuardFixture(t, [32]byte{17})
	depositTx := mustTx(t, fixture.request().GetOnChainUtxo().GetRawTx())
	baseTxid, vout := fixture.paidOutpoint(depositTx)
	fixture.addNodeSigningWithFixtureKey(fixture.newTree(baseTxid, vout, fixture.depositAddress),
		mustTx(t, fixture.request().GetRootTxSigningJob().GetRawTx()))

	_, _, _, _, err := loadAndValidateDepositAddress(
		fixture.ctx,
		btcnetwork.Regtest,
		fixture.finalizeRequest(),
		fixture.ownerIdentity.Public(),
		false,
	)
	require.NotContains(t, errorText(err), "backs no leaf")
	require.NotContains(t, errorText(err), "does not match its current signing key material")
}
