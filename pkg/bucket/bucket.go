package bucket

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bucketclass"
	"github.com/noobaa/noobaa-operator/v5/pkg/nb"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/system"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Cmd returns a CLI command
func Cmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bucket",
		Short: "Manage noobaa buckets",
	}
	cmd.AddCommand(
		CmdCreate(),
		CmdUpdate(),
		CmdUpdatePlacement(),
		CmdDelete(),
		CmdStatus(),
		CmdList(),
	)
	return cmd
}

// CmdCreate returns a CLI command
func CmdCreate() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create <bucket-name>",
		Short: "Create a NooBaa bucket",
		Run:   RunCreate,
	}
	cmd.Flags().Bool("force_md5_etag", false, "This flag enables md5 etag calculation for bucket")
	cmd.Flags().String("max-objects", "",
		"Set quota max objects quantity config to requested bucket")
	cmd.Flags().String("max-size", "",
		"Set quota max size config to requested bucket")
	cmd.Flags().Bool("strict-quota", false,
		"Enable synchronous quota checks. Requires max-size and/or max-objects")
	return cmd
}

// CmdUpdate returns a CLI command
func CmdUpdate() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update <bucket-name>",
		Short: "Update a NooBaa bucket",
		Run:   RunUpdate,
	}
	cmd.Flags().Bool("force_md5_etag", false, "This flag enables md5 etag calculation for bucket")
	cmd.Flags().String("max-objects", "",
		"Set quota max objects quantity config to requested bucket")
	cmd.Flags().String("max-size", "",
		"Set quota max size config to requested bucket")
	cmd.Flags().Bool("strict-quota", false,
		"Enable synchronous quota checks. --strict-quota=false clears strict mode when it is already set")
	cmd.Flags().String("deep-archive-resource", "",
		"Set or update the deep archive NamespaceStore resource for the bucket's archive policy")
	cmd.Flags().Bool("remove-archive-policy", false,
		"Remove the archive policy from the bucket")
	return cmd
}

// CmdUpdatePlacement returns a CLI command
func CmdUpdatePlacement() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update-placement <bucket-name>",
		Short: "Update the placement policy of a NooBaa bucket",
		Run:   RunUpdatePlacement,
	}
	cmd.Flags().String("placement", "",
		"Set placement policy - Mirror | Spread")
	cmd.Flags().StringSlice("backingstores", nil,
		"Set backing stores (use commas or multiple flags)")
	return cmd
}

// RunUpdatePlacement updates the placement policy (tier) of a non-OBC bucket.
func RunUpdatePlacement(cmd *cobra.Command, args []string) {
	log := util.Logger()
	if len(args) != 1 || args[0] == "" {
		log.Fatalf(`❌ Missing expected arguments: <bucket-name> %s`, cmd.UsageString())
	}
	bucketName := args[0]

	placement, _ := cmd.Flags().GetString("placement")
	backingStores, _ := cmd.Flags().GetStringSlice("backingstores")

	if placement == "" && len(backingStores) == 0 {
		log.Fatalf(`❌ Must provide --placement and/or --backingstores`)
	}
	if placement != "" {
		placement = strings.ToUpper(placement)
	}
	if placement != "" && placement != "SPREAD" && placement != "MIRROR" {
		log.Fatalf(`❌ Must provide valid placement: Mirror | Spread`)
	}
	if len(backingStores) == 0 {
		log.Fatalf(`❌ Must provide at least one backing store via --backingstores`)
	}

	nbClient := system.GetNBClient()

	bucketInfo, err := nbClient.ReadBucketAPI(nb.ReadBucketParams{Name: bucketName})
	if err != nil {
		log.Fatalf(`❌ Could not read bucket %q: %v`, bucketName, err)
	}

	if bucketInfo.BucketClaim != nil {
		log.Fatalf(`❌ Bucket %q is managed by BucketClass %q — update the BucketClass instead`,
			bucketName, bucketInfo.BucketClaim.BucketClass)
	}

	if bucketInfo.Tiering == nil || len(bucketInfo.Tiering.Tiers) == 0 {
		log.Fatalf(`❌ Bucket %q has no tiering policy`, bucketName)
	}

	// Verify all backing stores exist as pools in NooBaa
	for _, bs := range backingStores {
		_, err := nbClient.ReadPoolAPI(nb.ReadPoolParams{Name: bs})
		if err != nil {
			log.Fatalf(`❌ Backing store %q not found in NooBaa: %v`, bs, err)
		}
	}

	// Update the first tier (primary tier) of the bucket
	tierName := bucketInfo.Tiering.Tiers[0].Tier

	dataPlacement := placement
	if dataPlacement == "" {
		dataPlacement = "SPREAD"
	}

	err = nbClient.UpdateTierAPI(nb.UpdateTierParams{
		Name:          tierName,
		DataPlacement: dataPlacement,
		AttachedPools: backingStores,
	})
	if err != nil {
		log.Fatalf(`❌ Failed to update tier %q: %v`, tierName, err)
	}

	log.Infof("✅ Updated bucket %q placement to %s with backing stores %v", bucketName, dataPlacement, backingStores)
}

// CmdDelete returns a CLI command
func CmdDelete() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete <bucket-name>",
		Short: "Delete a NooBaa bucket",
		Run:   RunDelete,
	}
	return cmd
}

// CmdStatus returns a CLI command
func CmdStatus() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status <bucket-name>",
		Short: "Show the status of a NooBaa bucket",
		Run:   RunStatus,
	}
	return cmd
}

// CmdList returns a CLI command
func CmdList() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List NooBaa buckets",
		Run:   RunList,
		Args:  cobra.NoArgs,
	}
	return cmd
}

// RunCreate runs a CLI command. The default backingstore will be used as the underlying storage for buckets created using the CLI
func RunCreate(cmd *cobra.Command, args []string) {
	log := util.Logger()
	if len(args) != 1 || args[0] == "" {
		log.Fatalf(`Missing expected arguments: <bucket-name> %s`, cmd.UsageString())
	}
	bucketName := args[0]
	maxSize, _ := cmd.Flags().GetString("max-size")
	maxObjects, _ := cmd.Flags().GetString("max-objects")
	quotaMode, err := nb.QuotaModeChange("", quotaModeFromFlag(cmd))
	if err != nil {
		log.Fatalf(`❌ %s`, err)
	}
	if quotaMode == nb.QuotaModeStrict && maxSize == "" && maxObjects == "" {
		log.Fatalf(`❌ Must provide max-size and/or max-objects when using --strict-quota`)
	}

	nbClient := system.GetNBClient()

	bucketClass, err := bucketclass.GetDefaultBucketClass(options.Namespace)
	if err != nil {
		log.Fatal(fmt.Errorf("Failed to get default bucketclass with error: %v", err))
	}

	tierName, err := bucketclass.CreateTieringStructure(*bucketClass.Spec.PlacementPolicy, bucketName, nbClient)
	if err != nil {
		log.Fatal(fmt.Errorf("CreateTieringStructure for PlacementPolicy failed to create policy %q with error: %v", tierName, err))
	}

	forceMd5EtagPtr, err := util.GetBoolFlagPtr(cmd, "force_md5_etag")
	if err != nil {
		log.Fatal(err)
	}
	quota, err := prepareQuotaConfig(bucketName, maxSize, maxObjects)
	if err != nil {
		log.Fatalf(`❌ Could not create bucket "%q" quota validation failed %q`, bucketName, err)
	}
	if err = applyQuotaMode(&quota, quotaMode); err != nil {
		log.Fatalf(`❌ Could not create bucket "%q" quota validation failed %q`, bucketName, err)
	}

	err = nbClient.CreateBucketAPI(nb.CreateBucketParams{Name: bucketName, Tiering: tierName, ForceMd5Etag: forceMd5EtagPtr})
	if err != nil {
		log.Fatal(err)
	}
	// calling updateBucketAPI to update quota for bucket
	err = nbClient.UpdateBucketAPI(nb.CreateBucketParams{Name: bucketName, Quota: &quota})
	if err != nil {
		log.Fatal(err)
	}
	nb.WarnIfQuotaCappedByFree(bucketName, nil, nbClient, &quota, func(format string, args ...interface{}) {
		fmt.Fprintf(os.Stderr, "Warning: "+format+"\n", args...)
	})
}

// RunUpdate runs a CLI command
func RunUpdate(cmd *cobra.Command, args []string) {
	log := util.Logger()
	if len(args) != 1 || args[0] == "" {
		log.Fatalf(`Missing expected arguments: <bucket-name> %s`, cmd.UsageString())
	}
	bucketName := args[0]
	nbClient := system.GetNBClient()
	forceMd5EtagPtr, err := util.GetBoolFlagPtr(cmd, "force_md5_etag")
	if err != nil {
		log.Fatal(err)
	}
	maxSize, _ := cmd.Flags().GetString("max-size")
	maxObjects, _ := cmd.Flags().GetString("max-objects")
	quotaMode := quotaModeFromFlag(cmd)
	deepArchiveResource, _ := cmd.Flags().GetString("deep-archive-resource")
	removeArchivePolicy, _ := cmd.Flags().GetBool("remove-archive-policy")

	if deepArchiveResource != "" && removeArchivePolicy {
		log.Fatalf(`❌ Cannot use both --deep-archive-resource and --remove-archive-policy`)
	}

	updateParams := nb.CreateBucketParams{
		Name:         bucketName,
		ForceMd5Etag: forceMd5EtagPtr,
	}

	needBucketRead := maxSize != "" || maxObjects != "" || quotaMode != ""
	var bucketInfo nb.BucketInfo
	if needBucketRead {
		bucketInfo, err = nbClient.ReadBucketAPI(nb.ReadBucketParams{Name: bucketName})
		if err != nil {
			log.Fatalf(`❌ Could not read bucket %q: %v`, bucketName, err)
		}
	}

	if maxSize != "" || maxObjects != "" || quotaMode != "" {
		currentMode := ""
		if bucketInfo.Quota != nil {
			currentMode = bucketInfo.Quota.Mode
		}
		requestedMode := quotaMode
		quotaMode, err = nb.QuotaModeChange(currentMode, quotaMode)
		if err != nil {
			log.Fatalf(`❌ Could not update bucket %q: %s`, bucketName, err)
		}
		quota, err := mergeQuotaForUpdate(bucketInfo.Quota, bucketName, maxSize, maxObjects, requestedMode)
		if err != nil {
			log.Fatalf(`❌ Could not update bucket "%q", quota validation failed %q`, bucketName, err)
		}
		// --strict-quota alone already set mode and omitted size and quantity.
		// Both limits cleared removes the quota. Do not reapply a preserved strict mode.
		// An explicit --strict-quota with a limit still requires that limit.
		if requestedMode != nb.QuotaModeStrict || maxSize != "" || maxObjects != "" {
			if quota.Size != nil || quota.Quantity != nil || requestedMode == nb.QuotaModeStrict {
				if err = applyQuotaMode(&quota, quotaMode); err != nil {
					log.Fatalf(`❌ Could not update bucket "%q", quota validation failed %q`, bucketName, err)
				}
			}
		}
		if err := nb.ValidateQuotaAgainstBucketUsage(&bucketInfo, &quota); err != nil {
			log.Fatalf(`❌ Could not update bucket "%q", quota validation failed %v`, bucketName, err)
		}
		updateParams.Quota = &quota
	}

	if deepArchiveResource != "" {
		ns := &nbv1.NamespaceStore{
			TypeMeta:   metav1.TypeMeta{Kind: "NamespaceStore"},
			ObjectMeta: metav1.ObjectMeta{Name: deepArchiveResource, Namespace: options.Namespace},
		}
		if !util.KubeCheck(ns) {
			log.Fatalf(`❌ Could not update bucket %q archive policy: NamespaceStore %q not found in namespace %q`,
				bucketName, deepArchiveResource, options.Namespace)
		}
		if !util.IsArchiveNamespaceStore(ns) {
			log.Fatalf(`❌ Could not update bucket %q archive policy: NamespaceStore %q must have spec.archive=true`,
				bucketName, deepArchiveResource)
		}
		updateParams.ArchivePolicy = &nb.ArchivePolicyConfig{
			DeepArchiveResource: &nb.NamespaceResourceFullConfig{
				Resource: deepArchiveResource,
			},
		}
	}

	if removeArchivePolicy {
		updateParams.RemoveArchivePolicy = true
	}

	err = nbClient.UpdateBucketAPI(updateParams)
	if err != nil {
		log.Fatal(err)
	}
	nb.WarnIfQuotaCappedByFree(bucketName, nil, nbClient, updateParams.Quota, func(format string, args ...interface{}) {
		fmt.Fprintf(os.Stderr, "Warning: "+format+"\n", args...)
	})
}

// RunDelete runs a CLI command
func RunDelete(cmd *cobra.Command, args []string) {
	log := util.Logger()
	if len(args) != 1 || args[0] == "" {
		log.Fatalf(`Missing expected arguments: <bucket-name> %s`, cmd.UsageString())
	}
	bucketName := args[0]
	nbClient := system.GetNBClient()
	err := nbClient.DeleteBucketAPI(nb.DeleteBucketParams{Name: bucketName})
	if err != nil {
		log.Fatal(err)
	}
}

// RunStatus runs a CLI command
func RunStatus(cmd *cobra.Command, args []string) {
	log := util.Logger()
	if len(args) != 1 || args[0] == "" {
		log.Fatalf(`Missing expected arguments: <bucket-name> %s`, cmd.UsageString())
	}
	bucketName := args[0]
	nbClient := system.GetNBClient()
	b, err := nbClient.ReadBucketAPI(nb.ReadBucketParams{Name: bucketName})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("\n")
	fmt.Printf("Bucket status:\n")
	fmt.Printf("  %-22s : %s\n", "Bucket", b.Name)
	if b.BucketClaim != nil {
		fmt.Printf("  %-22s : %s\n", "OBC Namespace", b.BucketClaim.Namespace)
		fmt.Printf("  %-22s : %s\n", "OBC BucketClass", b.BucketClaim.BucketClass)
	}
	fmt.Printf("  %-22s : %s\n", "Type", b.BucketType)
	fmt.Printf("  %-22s : %s\n", "Mode", b.Mode)
	if b.ForceMd5Etag != nil {
		fmt.Printf("  %-22s : %t\n", "Force Md5 Etag", *b.ForceMd5Etag)
	}
	if b.PolicyModes != nil {
		fmt.Printf("  %-22s : %s\n", "ResiliencyStatus", b.PolicyModes.ResiliencyStatus)
		fmt.Printf("  %-22s : %s\n", "QuotaStatus", b.PolicyModes.QuotaStatus)
	}
	if b.ArchivePolicy != nil && b.ArchivePolicy.DeepArchiveResource != nil {
		fmt.Printf("  %-22s : %s\n", "Archive Resource", b.ArchivePolicy.DeepArchiveResource.Resource)
		if b.ArchivePolicy.DeepArchiveResource.Path != "" {
			fmt.Printf("  %-22s : %s\n", "Archive Path", b.ArchivePolicy.DeepArchiveResource.Path)
		}
	}
	if b.Undeletable != "" {
		fmt.Printf("  %-22s : %s\n", "Undeletable", b.Undeletable)
	}
	if b.NumObjects != nil {
		if b.BucketType == "NAMESPACE" {
			fmt.Printf("  %-22s : N/A\n", "Num Objects")
		} else {
			fmt.Printf("  %-22s : %d\n", "Num Objects", b.NumObjects.Value)
		}
	}
	if b.DataCapacity != nil {
		if b.BucketType == "NAMESPACE" {
			fmt.Printf("  %-22s : N/A\n", "Data Size")
			fmt.Printf("  %-22s : N/A\n", "Data Size Reduced")
			fmt.Printf("  %-22s : N/A\n", "Data Space Avail")
		} else {
			fmt.Printf("  %-22s : %s\n", "Data Size", nb.BigIntToHumanBytes(b.DataCapacity.Size))
			fmt.Printf("  %-22s : %s\n", "Data Size Reduced", nb.BigIntToHumanBytes(b.DataCapacity.SizeReduced))
			fmt.Printf("  %-22s : %s\n", "Data Space Avail", nb.BigIntToNonNegativeHumanBytes(b.DataCapacity.AvailableSizeToUpload))
			fmt.Printf("  %-22s : %s\n", "Num Objects Avail", nb.BigIntToNonNegativeString(b.DataCapacity.AvailableQuantityToUpload))
		}
	}
	fmt.Printf("\n")
}

// RunList runs a CLI command
func RunList(cmd *cobra.Command, args []string) {
	log := util.Logger()
	nbClient := system.GetNBClient()
	list, err := nbClient.ListBucketsAPI(nb.ListBucketsParams{})
	if err != nil {
		log.Fatal(err)
	}
	if len(list.Buckets) == 0 {
		fmt.Printf("No buckets found.\n")
		return
	}
	table := (&util.PrintTable{}).AddRow("BUCKET-NAME")
	for i := range list.Buckets {
		b := &list.Buckets[i]
		table.AddRow(b.Name)
	}
	fmt.Printf("\n")
	fmt.Print(table.String())
	fmt.Printf("\n")
}

func prepareQuotaConfig(bucketName string, maxSize string, maxObjects string) (nb.QuotaConfig, error) {
	var bucketMaxSize, bucketMaxObjects int64
	quota := nb.QuotaConfig{}

	// validate quota config for bucket
	if err := util.ValidateQuotaConfig(bucketName, maxSize, maxObjects); err != nil {
		return quota, err
	}

	if maxSize != "" {
		quantity, _ := resource.ParseQuantity(maxSize)
		bucketMaxSize = quantity.Value()
		if bucketMaxSize > 0 {
			f, u := nb.GetBytesAndUnits(bucketMaxSize, 2)
			quota.Size = &nb.SizeQuotaConfig{Value: f, Unit: u}
		}
	}
	if maxObjects != "" {
		bucketMaxObjects, _ = strconv.ParseInt(maxObjects, 10, 64)
		if bucketMaxObjects > 0 {
			quota.Quantity = &nb.QuantityQuotaConfig{Value: int(bucketMaxObjects)}
		}
	}

	return quota, nil
}

// mergeQuotaForUpdate applies CLI quota flags on top of the quota returned by read_bucket.
// requestedMode strict with neither limit omits size and quantity and keeps mode strict.
func mergeQuotaForUpdate(existing *nb.QuotaConfig, bucketName string, maxSize string, maxObjects string, requestedMode string) (mergedQuota nb.QuotaConfig, err error) {
	if requestedMode == nb.QuotaModeStrict && maxSize == "" && maxObjects == "" {
		return nb.QuotaConfig{Mode: nb.QuotaModeStrict}, nil
	}
	if err := util.ValidateQuotaConfig(bucketName, maxSize, maxObjects); err != nil {
		return mergedQuota, err
	}
	if existing != nil {
		mergedQuota.Mode = existing.Mode
		if existing.Size != nil {
			mergedQuota.Size = &nb.SizeQuotaConfig{
				Value: existing.Size.Value,
				Unit:  existing.Size.Unit,
			}
		}
		if existing.Quantity != nil {
			mergedQuota.Quantity = &nb.QuantityQuotaConfig{
				Value: existing.Quantity.Value,
			}
		}
	}
	if maxSize != "" {
		quantity, parseErr := resource.ParseQuantity(maxSize)
		if parseErr != nil {
			return mergedQuota, parseErr
		}
		sizeBytes := quantity.Value()
		if sizeBytes > 0 {
			f, u := nb.GetBytesAndUnits(sizeBytes, 2)
			mergedQuota.Size = &nb.SizeQuotaConfig{Value: f, Unit: u}
		} else {
			mergedQuota.Size = nil
		}
	}
	if maxObjects != "" {
		bucketMaxObjects, parseErr := strconv.ParseInt(maxObjects, 10, 32)
		if parseErr != nil {
			return mergedQuota, parseErr
		}
		if bucketMaxObjects > 0 {
			mergedQuota.Quantity = &nb.QuantityQuotaConfig{Value: int(bucketMaxObjects)}
		} else {
			mergedQuota.Quantity = nil
		}
	}
	// A quota with no limits has no mode. RunUpdate sends this empty quota to remove it.
	if mergedQuota.Size == nil && mergedQuota.Quantity == nil {
		mergedQuota.Mode = ""
	}
	return mergedQuota, nil
}

// quotaModeFromFlag returns strict or async when --strict-quota was passed.
// An empty result means the flag was left unset, so the existing mode is kept.
func quotaModeFromFlag(cmd *cobra.Command) string {
	if cmd.Flags().Lookup("strict-quota") == nil || !cmd.Flags().Changed("strict-quota") {
		return ""
	}
	strictQuota, err := cmd.Flags().GetBool("strict-quota")
	if err != nil {
		return ""
	}
	return nb.QuotaModeForFlag(strictQuota)
}

// applyQuotaMode sets quota mode when the CLI selected one.
// Strict mode requires a positive size or object limit. Async mode does not.
// When the flag is omitted, a quota limit with no mode is stored as async.
// An existing strict mode is left unchanged.
func applyQuotaMode(quota *nb.QuotaConfig, mode string) error {
	if quota == nil {
		return nil
	}
	if mode == "" {
		if quota.Mode == "" && (quota.Size != nil || quota.Quantity != nil) {
			quota.Mode = nb.QuotaModeAsync
		}
		return nil
	}
	if mode == nb.QuotaModeAsync {
		quota.Mode = nb.QuotaModeAsync
		return nil
	}
	if mode != nb.QuotaModeStrict {
		return fmt.Errorf("quota mode must be strict or async")
	}
	if quota.Size == nil && quota.Quantity == nil {
		return fmt.Errorf("strict quota requires max-size and/or max-objects")
	}
	quota.Mode = nb.QuotaModeStrict
	return nil
}
