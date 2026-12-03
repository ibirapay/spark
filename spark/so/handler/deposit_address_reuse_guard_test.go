package handler

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lightsparkdev/spark/common"
	"github.com/lightsparkdev/spark/common/btcnetwork"
	"github.com/lightsparkdev/spark/common/keys"
	pb "github.com/lightsparkdev/spark/proto/spark"
	"github.com/lightsparkdev/spark/so"
	"github.com/lightsparkdev/spark/so/db"
	"github.com/lightsparkdev/spark/so/ent"
	"github.com/lightsparkdev/spark/so/ent/depositaddress"
	"github.com/lightsparkdev/spark/so/ent/predicate"
	st "github.com/lightsparkdev/spark/so/ent/schema/schematype"
)

// A deposit address is only offered to a client if no tree node signs with its keyshare. Two
// UTXOs behind one keyshare means the next transfer of either node strands the other, which is
// how a mainnet deposit ended up unclaimable.
func TestQueryUnusedDepositAddressesSkipsClaimedAndReblindedAddresses(t *testing.T) {
	ctx, _ := db.NewTestSQLiteContext(t)
	tx, err := ent.GetDbFromContext(ctx)
	require.NoError(t, err)
	rng := rand.NewChaCha8([32]byte{7})

	ownerIdentityKey := keys.MustGeneratePrivateKeyFromRand(rng)
	ownerSigningKey := keys.MustGeneratePrivateKeyFromRand(rng)
	network := btcnetwork.Regtest

	newKeyshare := func() *ent.SigningKeyshare {
		secretShare := keys.MustGeneratePrivateKeyFromRand(rng)
		keyshare, err := tx.SigningKeyshare.Create().
			SetStatus(st.KeyshareStatusAvailable).
			SetSecretShare(secretShare).
			SetPublicShares(map[string]keys.Public{"test": secretShare.Public()}).
			SetPublicKey(keys.MustGeneratePrivateKeyFromRand(rng).Public()).
			SetMinSigners(2).
			SetCoordinatorIndex(0).
			Save(ctx)
		require.NoError(t, err)
		return keyshare
	}

	newDepositAddress := func(keyshare *ent.SigningKeyshare) string {
		address, err := common.P2TRAddressFromPublicKey(
			ownerSigningKey.Public().Add(keyshare.PublicKey),
			network,
		)
		require.NoError(t, err)
		_, err = tx.DepositAddress.Create().
			SetAddress(address).
			SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
			SetOwnerSigningPubkey(ownerSigningKey.Public()).
			SetSigningKeyshare(keyshare).
			SetNetwork(network).
			SetIsStatic(false).
			Save(ctx)
		require.NoError(t, err)
		return address
	}

	// Usable: no tree node references this keyshare and its script still matches its key.
	unusedAddress := newDepositAddress(newKeyshare())

	// Claimed: a tree node signs with this keyshare, so the key is already backing a leaf.
	claimedKeyshare := newKeyshare()
	claimedAddress := newDepositAddress(claimedKeyshare)
	claimedVerifyingKey := ownerSigningKey.Public().Add(claimedKeyshare.PublicKey)
	createTime := time.Now()
	tree, err := tx.Tree.Create().
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetNetwork(network).
		SetStatus(st.TreeStatusAvailable).
		SetBaseTxid(st.NewRandomTxIDForTesting(t)).
		SetVout(0).
		Save(ctx)
	require.NoError(t, err)
	rawTx := createOldBitcoinTxBytes(t, claimedVerifyingKey)
	_, err = tx.TreeNode.Create().
		SetCreateTime(createTime).
		SetTree(tree).
		SetNetwork(network).
		SetStatus(st.TreeNodeStatusAvailable).
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetOwnerSigningPubkey(ownerSigningKey.Public()).
		SetValue(10000).
		SetVerifyingPubkey(claimedVerifyingKey).
		SetSigningKeyshare(claimedKeyshare).
		SetRawTx(rawTx).
		SetRawRefundTx(rawTx).
		SetDirectTx(rawTx).
		SetDirectRefundTx(rawTx).
		SetDirectFromCpfpRefundTx(rawTx).
		SetVout(0).
		Save(ctx)
	require.NoError(t, err)

	// Re-blinded: nothing references this keyshare, but its published script no longer matches
	// the key it is stored with, so no claim could ever co-sign an output paid to it.
	reblindedKey := keys.MustGeneratePrivateKeyFromRand(rng)
	reblindedKeyshare := newKeyshare()
	reblindedAddress, err := common.P2TRAddressFromPublicKey(
		ownerSigningKey.Public().Add(reblindedKeyshare.PublicKey),
		network,
	)
	require.NoError(t, err)
	_, err = tx.DepositAddress.Create().
		SetAddress(reblindedAddress).
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetOwnerSigningPubkey(ownerSigningKey.Public()).
		SetSigningKeyshare(reblindedKeyshare).
		SetNetwork(network).
		SetIsStatic(false).
		Save(ctx)
	require.NoError(t, err)
	_, err = reblindedKeyshare.Update().SetPublicKey(reblindedKey.Public()).Save(ctx)
	require.NoError(t, err)

	handler := NewTreeQueryHandler(&so.Config{})
	query := func(offset, limit int64) *pb.QueryUnusedDepositAddressesResponse {
		resp, err := handler.QueryUnusedDepositAddresses(ctx, &pb.QueryUnusedDepositAddressesRequest{
			IdentityPublicKey: ownerIdentityKey.Public().Serialize(),
			Network:           pb.Network_REGTEST,
			Offset:            offset,
			Limit:             limit,
		})
		require.NoError(t, err)
		return resp
	}

	resp := query(0, 0)
	var listed []string
	for _, result := range resp.DepositAddresses {
		listed = append(listed, result.DepositAddress)
	}
	require.Contains(t, listed, unusedAddress)
	require.NotContains(t, listed, claimedAddress)
	require.NotContains(t, listed, reblindedAddress)
	require.EqualValues(t, -1, resp.Offset)

	// A page can legitimately come back empty while the query has more rows: the offset must keep
	// pointing at the next row of the filtered query, or the client stops paging and never sees the
	// usable address behind it.
	firstPage := query(0, 1)
	require.Empty(t, firstPage.DepositAddresses)
	require.EqualValues(t, 1, firstPage.Offset)

	secondPage := query(firstPage.Offset, 1)
	require.Len(t, secondPage.DepositAddresses, 1)
	require.Equal(t, unusedAddress, secondPage.DepositAddresses[0].DepositAddress)
}

// The quota in GenerateDepositAddress and the listing that offers addresses to clients have to agree on
// what "used" means. Counting addresses a leaf already signs with makes an identity run out of
// addresses while having nothing claimable - which is what stopped a mainnet top-up.
func TestDepositAddressQuotaCountsOnlyAddressesThatCanBeClaimed(t *testing.T) {
	ctx, _ := db.NewTestSQLiteContext(t)
	tx, err := ent.GetDbFromContext(ctx)
	require.NoError(t, err)
	rng := rand.NewChaCha8([32]byte{21})

	ownerIdentityKey := keys.MustGeneratePrivateKeyFromRand(rng)
	ownerSigningKey := keys.MustGeneratePrivateKeyFromRand(rng)
	network := btcnetwork.Mainnet

	newAddressWithKeyshare := func() (*ent.DepositAddress, *ent.SigningKeyshare) {
		secretShare := keys.MustGeneratePrivateKeyFromRand(rng)
		keyshare, err := tx.SigningKeyshare.Create().
			SetStatus(st.KeyshareStatusAvailable).
			SetSecretShare(secretShare).
			SetPublicShares(map[string]keys.Public{"test": secretShare.Public()}).
			SetPublicKey(keys.MustGeneratePrivateKeyFromRand(rng).Public()).
			SetMinSigners(2).
			SetCoordinatorIndex(0).
			Save(ctx)
		require.NoError(t, err)
		address, err := common.P2TRAddressFromPublicKey(ownerSigningKey.Public().Add(keyshare.PublicKey), network)
		require.NoError(t, err)
		created, err := tx.DepositAddress.Create().
			SetAddress(address).
			SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
			SetOwnerSigningPubkey(ownerSigningKey.Public()).
			SetSigningKeyshare(keyshare).
			SetNetwork(network).
			SetIsStatic(false).
			Save(ctx)
		require.NoError(t, err)
		return created, keyshare
	}

	// One address nothing has used yet, and one whose key already signs a leaf.
	claimable, _ := newAddressWithKeyshare()
	used, usedKeyshare := newAddressWithKeyshare()

	verifyingKey := used.OwnerSigningPubkey.Add(usedKeyshare.PublicKey)
	rawTx := createOldBitcoinTxBytes(t, verifyingKey)
	tree, err := tx.Tree.Create().
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetNetwork(network).
		SetStatus(st.TreeStatusAvailable).
		SetBaseTxid(st.NewRandomTxIDForTesting(t)).
		SetVout(0).
		Save(ctx)
	require.NoError(t, err)
	_, err = tx.TreeNode.Create().
		SetCreateTime(time.Now()).
		SetTree(tree).
		SetNetwork(network).
		SetStatus(st.TreeNodeStatusAvailable).
		SetOwnerIdentityPubkey(ownerIdentityKey.Public()).
		SetOwnerSigningPubkey(ownerSigningKey.Public()).
		SetValue(10000).
		SetVerifyingPubkey(verifyingKey).
		SetSigningKeyshare(usedKeyshare).
		SetRawTx(rawTx).
		SetRawRefundTx(rawTx).
		SetDirectTx(rawTx).
		SetDirectRefundTx(rawTx).
		SetDirectFromCpfpRefundTx(rawTx).
		SetVout(0).
		Save(ctx)
	require.NoError(t, err)

	quota := func(extra ...predicate.DepositAddress) int {
		count, err := tx.DepositAddress.Query().
			Where(
				depositaddress.OwnerIdentityPubkey(ownerIdentityKey.Public()),
				depositaddress.IsStatic(false),
				depositaddress.NetworkEQ(network),
				depositaddress.Not(depositaddress.HasTree()),
			).
			Where(extra...).
			Count(ctx)
		require.NoError(t, err)
		return count
	}

	// What the quota counted before: both rows, neither of which the client can use.
	require.Equal(t, 2, quota())
	// What it counts now: only the address that can actually be claimed.
	require.Equal(t, 1, quota(depositAddressUnusedByLeaf()))

	// The listing agrees with the new number.
	resp, err := NewTreeQueryHandler(&so.Config{}).QueryUnusedDepositAddresses(ctx, &pb.QueryUnusedDepositAddressesRequest{
		IdentityPublicKey: ownerIdentityKey.Public().Serialize(),
		Network:           pb.Network_MAINNET,
	})
	require.NoError(t, err)
	var listed []string
	for _, result := range resp.DepositAddresses {
		listed = append(listed, result.DepositAddress)
	}
	require.Equal(t, []string{claimable.Address}, listed)
	require.NotContains(t, listed, used.Address)
}
