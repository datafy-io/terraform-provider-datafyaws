package ec2

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/arn"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/hashicorp/aws-sdk-go-base/v2/awsv1shim/v2/tfawserr"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/customdiff"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/id"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/retry"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	"github.com/hashicorp/terraform-provider-aws/internal/conns"
	"github.com/hashicorp/terraform-provider-aws/internal/datafy"
	"github.com/hashicorp/terraform-provider-aws/internal/errs/sdkdiag"
	"github.com/hashicorp/terraform-provider-aws/internal/slices"
	tftags "github.com/hashicorp/terraform-provider-aws/internal/tags"
	"github.com/hashicorp/terraform-provider-aws/internal/tfresource"
	"github.com/hashicorp/terraform-provider-aws/internal/verify"
	"github.com/hashicorp/terraform-provider-aws/names"
	"golang.org/x/sync/errgroup"
)

var (
	// datafyModeAttrs select whether and how a volume is datafied.
	datafyModeAttrs = []string{datafy.AttrAutoscaling, datafy.AttrPerformance, datafy.AttrPerformanceTier}

	// datafyMutableAttrs are the attributes a datafied volume still accepts changes to, which
	// reach Datafy as a volume modification rather than Terraform as an update.
	datafyMutableAttrs = []string{"size", "iops", "throughput"}
)

// @SDKResource("aws_ebs_volume", name="EBS Volume")
// @Tags(identifierAttribute="id")
func ResourceEBSVolume() *schema.Resource {
	return &schema.Resource{
		CreateWithoutTimeout: resourceEBSVolumeCreate,
		ReadWithoutTimeout:   resourceEBSVolumeRead,
		UpdateWithoutTimeout: resourceEBSVolumeUpdate,
		DeleteWithoutTimeout: resourceEBSVolumeDelete,

		Importer: &schema.ResourceImporter{
			StateContext: schema.ImportStatePassthroughContext,
		},

		Timeouts: &schema.ResourceTimeout{
			Create: schema.DefaultTimeout(5 * time.Minute),
			Update: schema.DefaultTimeout(5 * time.Minute),
			Delete: schema.DefaultTimeout(5 * time.Minute),
		},

		CustomizeDiff: customdiff.Sequence(
			resourceDatafyEBSVolumeCustomizeDiff,
			resourceEBSVolumeCustomizeDiff,
			verify.SetTagsDiff,
			func(_ context.Context, diff *schema.ResourceDiff, _ any) error {
				if tags, ok := diff.Get(names.AttrTags).(map[string]any); ok {
					return datafy.ValidateNoDatafyTags(tags)
				}
				return nil
			},
			func(ctx context.Context, diff *schema.ResourceDiff, meta interface{}) error {
				// The datafy attributes are governed by resourceDatafyEBSVolumeCustomizeDiff.
				changes := slices.Filter(diff.GetChangedKeysPrefix(""), func(s string) bool {
					isAttr := func(attr string) bool { return attr == s }
					return !strings.HasPrefix(s, "tags.") && !slices.Any(datafyMutableAttrs, isAttr) && !slices.Any(datafyModeAttrs, isAttr)
				})
				if len(changes) > 0 {
					dc := meta.(*conns.AWSClient).DatafyClient()
					if datafyVolume, datafyErr := dc.GetVolume(ctx, diff.Id()); datafyErr == nil {
						if datafyVolume.IsManaged {
							return fmt.Errorf("can't modify datafied EBS Volume (%s). Changed keys: (%s)", diff.Id(), strings.Join(changes, ","))
						}
					}
				}
				return nil
			},
		),

		Schema: map[string]*schema.Schema{
			"arn": {
				Type:     schema.TypeString,
				Computed: true,
			},
			// Do not give these a Default: volumes provisioned by provider versions that
			// predate an attribute hold nil for it in state, and a default would plan a
			// phantom "nil -> zero value" change for them.
			datafy.AttrAutoscaling: {
				Type:     schema.TypeBool,
				Optional: true,
				Description: fmt.Sprintf("Create the volume as a Datafy volume optimized for capacity, instead of a standard EBS volume. "+
					"Can be combined with `%[1]s`. "+
					"This attribute is immutable: it can't be set, unset, or changed on an existing volume; it can only be removed from the configuration once the volume is no longer datafied.",
					datafy.AttrPerformance),
			},
			datafy.AttrPerformance: {
				Type:     schema.TypeBool,
				Optional: true,
				Description: fmt.Sprintf("Create the volume as a Datafy volume optimized for performance, instead of a standard EBS volume. "+
					"The optimization is an array of backing volumes, whose size `%[1]s` states. Can be combined with `%[2]s`. "+
					"This attribute is immutable: it can't be set, unset, or changed on an existing volume; it can only be removed from the configuration once the volume is no longer datafied.",
					datafy.AttrPerformanceTier, datafy.AttrAutoscaling),
			},
			// Tiers below the default array of two are not expressible: they are what a volume
			// with no performance optimization already has, which leaving the flag off asks for.
			datafy.AttrPerformanceTier: {
				Type:         schema.TypeInt,
				Optional:     true,
				ValidateFunc: validation.IntInSlice(datafy.PerformanceTiers),
				Description: fmt.Sprintf("Number of backing volumes in the Datafy performance array, one of %[1]v. Required by, and valid only with, `%[2]s`. "+
					"With an array, `iops` and `throughput` state what the array delivers in total rather than per volume. "+
					"This attribute is immutable: it can't be set, unset, or changed on an existing volume; it can only be removed from the configuration once the volume is no longer datafied.",
					datafy.PerformanceTiers, datafy.AttrPerformance),
			},
			"availability_zone": {
				Type:     schema.TypeString,
				Required: true,
				ForceNew: true,
			},
			"encrypted": {
				Type:     schema.TypeBool,
				Optional: true,
				Computed: true,
				ForceNew: true,
			},
			"final_snapshot": {
				Type:     schema.TypeBool,
				Optional: true,
				Default:  false,
			},
			"iops": {
				Type:     schema.TypeInt,
				Optional: true,
				Computed: true,
			},
			"kms_key_id": {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				ForceNew:     true,
				ValidateFunc: verify.ValidARN,
			},
			"multi_attach_enabled": {
				Type:     schema.TypeBool,
				Optional: true,
				ForceNew: true,
			},
			"outpost_arn": {
				Type:         schema.TypeString,
				Optional:     true,
				ForceNew:     true,
				ValidateFunc: verify.ValidARN,
			},
			"size": {
				Type:         schema.TypeInt,
				Optional:     true,
				Computed:     true,
				AtLeastOneOf: []string{"size", "snapshot_id"},
			},
			"snapshot_id": {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				ForceNew:     true,
				AtLeastOneOf: []string{"size", "snapshot_id"},
			},
			names.AttrTags:    tftags.TagsSchema(),
			names.AttrTagsAll: tftags.TagsSchemaComputed(),
			"throughput": {
				Type:     schema.TypeInt,
				Optional: true,
				Computed: true,
			},
			"type": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
			},
		},
	}
}

func resourceEBSVolumeCreate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	var diags diag.Diagnostics
	conn := meta.(*conns.AWSClient).EC2Conn()

	input := &ec2.CreateVolumeInput{
		AvailabilityZone:  aws.String(d.Get("availability_zone").(string)),
		ClientToken:       aws.String(id.UniqueId()),
		TagSpecifications: getTagSpecificationsIn(ctx, ec2.ResourceTypeVolume),
	}

	if value, ok := d.GetOk("encrypted"); ok {
		input.Encrypted = aws.Bool(value.(bool))
	}

	if value, ok := d.GetOk("iops"); ok {
		input.Iops = aws.Int64(int64(value.(int)))
	}

	if value, ok := d.GetOk("kms_key_id"); ok {
		input.KmsKeyId = aws.String(value.(string))
	}

	if value, ok := d.GetOk("multi_attach_enabled"); ok {
		input.MultiAttachEnabled = aws.Bool(value.(bool))
	}

	if value, ok := d.GetOk("outpost_arn"); ok {
		input.OutpostArn = aws.String(value.(string))
	}

	if value, ok := d.GetOk("size"); ok {
		input.Size = aws.Int64(int64(value.(int)))
	}

	if value, ok := d.GetOk("snapshot_id"); ok {
		input.SnapshotId = aws.String(value.(string))
	}

	if value, ok := d.GetOk("throughput"); ok {
		input.Throughput = aws.Int64(int64(value.(int)))
	}

	if value, ok := d.GetOk("type"); ok {
		input.VolumeType = aws.String(value.(string))
	}

	if snapshotId := aws.StringValue(input.SnapshotId); snapshotId != "" && !strings.HasPrefix(snapshotId, "dsnap-") {
		snapshot, err := FindSnapshotByID(ctx, conn, snapshotId)
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "describing snapshot (%s): %s", snapshotId, err)
		}
		if dsnapId := datafy.GetDatafySnapshotId(snapshot.Tags); dsnapId != "" {
			return sdkdiag.AppendErrorf(diags, "cannot create EBS Volume from snapshot (%s): this snapshot belongs to Datafy snapshot %q. "+
				"To restore from this snapshot, use the Datafy snapshot ID (e.g. snapshot_id = %q) instead.", snapshotId, dsnapId, dsnapId)
		}
	}

	if snapshotId := aws.StringValue(input.SnapshotId); strings.HasPrefix(snapshotId, "dsnap-") {
		restoreRequest := datafy.CreateVolumeFromSnapshotRequest{
			DatafySnapshotId: snapshotId,
			AvailabilityZone: aws.StringValue(input.AvailabilityZone),
			Iops:             int32(aws.Int64Value(input.Iops)),
			Throughput:       int32(aws.Int64Value(input.Throughput)),
			Tags: func() map[string]string {
				tags := make(map[string]string)
				for _, ts := range input.TagSpecifications {
					if aws.StringValue(ts.ResourceType) != ec2.ResourceTypeVolume {
						continue
					}
					for _, t := range ts.Tags {
						tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
					}
				}
				return tags
			}(),
		}
		// A datafy mode attribute goes to Datafy only when set, which compares it with the
		// snapshot's mode; one left out restores the snapshot's own.
		if v, ok := d.GetOk(datafy.AttrAutoscaling); ok {
			restoreRequest.Autoscaling = aws.Bool(v.(bool))
		}
		if v, ok := d.GetOk(datafy.AttrPerformance); ok {
			restoreRequest.Performance = aws.Bool(v.(bool))
		}
		if v, ok := d.GetOk(datafy.AttrPerformanceTier); ok {
			restoreRequest.PerformanceTier = int32(v.(int))
		}

		dc := meta.(*conns.AWSClient).DatafyClient()
		restoredVolume, err := dc.CreateVolumeFromSnapshot(ctx, restoreRequest)
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "creating EBS Volume from datafy snapshot (%s): %s", snapshotId, err)
		}
		d.SetId(restoredVolume.VolumeId)

		dvo, err := conn.DescribeVolumes(datafy.DescribeDatafiedVolumesInput(d.Id()))
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s): %s", d.Id(), err)
		} else if len(dvo.Volumes) == 0 {
			return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s)", d.Id())
		}

		for _, volume := range dvo.Volumes {
			datafyVolumeId := aws.StringValue(volume.VolumeId)
			if _, err := WaitVolumeCreated(ctx, conn, datafyVolumeId, d.Timeout(schema.TimeoutCreate)); err != nil {
				return sdkdiag.AppendErrorf(diags, "waiting for datafy volume (%s) of EBS Volume (%s) create: %s", datafyVolumeId, d.Id(), err)
			}
		}

		volume := dvo.Volumes[0]
		arn := arn.ARN{
			Partition: meta.(*conns.AWSClient).Partition,
			Service:   names.EC2,
			Region:    meta.(*conns.AWSClient).Region,
			AccountID: meta.(*conns.AWSClient).AccountID,
			Resource:  fmt.Sprintf("volume/%s", d.Id()),
		}
		// A leg carries only its share of a performance array's iops and throughput; the
		// volume's own values are the ones Datafy reports, as on Read.
		datafyVolume, err := dc.GetVolume(ctx, d.Id())
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "reading EBS Volume (%s) from Datafy: %s", d.Id(), err)
		}

		d.Set("arn", arn.String())
		d.Set("availability_zone", volume.AvailabilityZone)
		d.Set("encrypted", volume.Encrypted)
		d.Set("iops", datafyVolume.Iops)
		d.Set("kms_key_id", volume.KmsKeyId)
		d.Set("multi_attach_enabled", volume.MultiAttachEnabled)
		d.Set("outpost_arn", datafyOutpostARN(volume, d.Id()))
		d.Set("size", restoredVolume.VolumeSizeGB)
		d.Set("snapshot_id", snapshotId)
		d.Set("throughput", datafyVolume.Throughput)
		d.Set("type", volume.VolumeType)

		SetTagsOut(ctx, datafy.RemoveDatafyTags(volume.Tags))

		return diags
	}

	autoscaling, performance := d.Get(datafy.AttrAutoscaling).(bool), d.Get(datafy.AttrPerformance).(bool)
	if autoscaling || performance {
		tier := d.Get(datafy.AttrPerformanceTier).(int)
		if err := validateDatafyPerformance(performance, tier); err != nil {
			return sdkdiag.AppendFromErr(diags, err)
		}

		dc := meta.(*conns.AWSClient).DatafyClient()
		var iops *int32
		if input.Iops != nil {
			v := int32(aws.Int64Value(input.Iops))
			iops = &v
		}
		var throughput *int32
		if input.Throughput != nil {
			v := int32(aws.Int64Value(input.Throughput))
			throughput = &v
		}
		datafyVolume, err := dc.CreateDatafiedVolume(ctx, datafy.CreateVolumeRequest{
			AvailabilityZone: aws.StringValue(input.AvailabilityZone),
			DiskSize:         aws.Int64Value(input.Size),
			Iops:             iops,
			Throughput:       throughput,
			Encrypted:        input.Encrypted,
			KmsKeyId:         aws.StringValue(input.KmsKeyId),
			Autoscaling:      autoscaling,
			Performance:      performance,
			PerformanceTier:  int32(tier),
			Tags:             datafy.TagsFrom(input.TagSpecifications, ec2.ResourceTypeVolume),
		})
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "creating datafied EBS Volume: %s", err)
		}
		d.SetId(aws.StringValue(datafyVolume.VolumeId))

		dvo, err := conn.DescribeVolumes(datafy.DescribeDatafiedVolumesInput(d.Id()))
		if err != nil {
			return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s): %s", d.Id(), err)
		} else if len(dvo.Volumes) == 0 {
			return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s)", d.Id())
		}

		for _, volume := range dvo.Volumes {
			datafyVolumeId := aws.StringValue(volume.VolumeId)
			if _, err := WaitVolumeCreated(ctx, conn, datafyVolumeId, d.Timeout(schema.TimeoutCreate)); err != nil {
				return sdkdiag.AppendErrorf(diags, "waiting for datafy volume (%s) of EBS Volume (%s) create: %s", datafyVolumeId, d.Id(), err)
			}
		}

		volume := dvo.Volumes[0]
		arnVal := arn.ARN{
			Partition: meta.(*conns.AWSClient).Partition,
			Service:   names.EC2,
			Region:    meta.(*conns.AWSClient).Region,
			AccountID: meta.(*conns.AWSClient).AccountID,
			Resource:  fmt.Sprintf("volume/%s", d.Id()),
		}
		d.Set("arn", arnVal.String())
		d.Set("availability_zone", volume.AvailabilityZone)
		d.Set("encrypted", volume.Encrypted)
		d.Set("kms_key_id", volume.KmsKeyId)
		d.Set("multi_attach_enabled", volume.MultiAttachEnabled)
		d.Set("outpost_arn", volume.OutpostArn)
		d.Set("type", volume.VolumeType)
		d.Set("size", aws.Int32Value(datafyVolume.Size))
		d.Set("iops", aws.Int32Value(datafyVolume.Iops))
		d.Set("throughput", aws.Int32Value(datafyVolume.Throughput))

		SetTagsOut(ctx, datafy.RemoveDatafyTags(volume.Tags))

		return diags
	}

	output, err := conn.CreateVolumeWithContext(ctx, input)

	if err != nil {
		return sdkdiag.AppendErrorf(diags, "creating EBS Volume: %s", err)
	}

	d.SetId(aws.StringValue(output.VolumeId))

	if _, err := WaitVolumeCreated(ctx, conn, d.Id(), d.Timeout(schema.TimeoutCreate)); err != nil {
		return sdkdiag.AppendErrorf(diags, "waiting for EBS Volume (%s) create: %s", d.Id(), err)
	}

	return append(diags, resourceEBSVolumeRead(ctx, d, meta)...)
}

func resourceEBSVolumeRead(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	var diags diag.Diagnostics
	conn := meta.(*conns.AWSClient).EC2Conn()

	volume, err := FindEBSVolumeByID(ctx, conn, d.Id())

	// The schema requires an availability zone, so an empty one means there is no prior state:
	// the volume is being imported.
	importing := d.Get("availability_zone").(string) == ""

	if !d.IsNewResource() && tfresource.NotFound(err) {
		volumeId := d.Id()

		// if not found on aws, it may mean we datafied it and deleted the volume
		dc := meta.(*conns.AWSClient).DatafyClient()
		if datafyVolume, err := dc.GetVolume(ctx, volumeId); err == nil {
			// if the volume was replaced (new source due to undatafy), it means the new
			// volume is now the source volume, and we need to set the "new" values from aws
			if datafyVolume.ReplacedBy != "" {
				d.SetId(datafyVolume.ReplacedBy)

				return append(
					sdkdiag.AppendWarningf(diags, "new EBS Volume (%s) has been created to replace the undatafied EBS Volume (%s)", datafyVolume.ReplacedBy, volumeId),
					resourceEBSVolumeRead(ctx, d, meta)...,
				)
			}

			// if we are managing this volume, just return the state as is after updating the tags
			if datafyVolume.IsManaged {
				dvo, err := conn.DescribeVolumes(datafy.DescribeDatafiedVolumesInput(volumeId))
				if err != nil {
					return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s): %s", volumeId, err)
				} else if len(dvo.Volumes) == 0 {
					return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s)", volumeId)
				}

				// With no state to keep, the attributes the datafy volumes share with the
				// source volume they replace are read from one of them, and the datafy
				// attributes from the array shape Datafy reports, so the configuration must
				// state that shape.
				if importing {
					volume := dvo.Volumes[0]
					resourceEBSVolumeFlatten(ctx, meta, volume, d)
					d.Set("outpost_arn", datafyOutpostARN(volume, volumeId))
					// Read never sets it, and the null an import leaves would plan a change to the
					// default, which a datafied volume rejects.
					d.Set("final_snapshot", false)

					if mode := datafyVolume.Mode; mode != nil {
						d.Set(datafy.AttrAutoscaling, mode.Autoscaler)
						d.Set(datafy.AttrPerformance, mode.Performance)
						if mode.Performance {
							d.Set(datafy.AttrPerformanceTier, mode.ArraySize)
						}
					}
				}

				d.Set("size", datafyVolume.Size)
				d.Set("iops", datafyVolume.Iops)
				d.Set("throughput", datafyVolume.Throughput)

				SetTagsOut(ctx, datafy.RemoveDatafyTags(dvo.Volumes[0].Tags))
				return diags
			}
		} else if !datafy.NotFound(err) {
			return sdkdiag.AppendErrorf(diags, "reading EBS Volume (%s): %s", volumeId, err)
		}

		log.Printf("[WARN] EBS Volume %s not found, removing from state", volumeId)
		d.SetId("")
		return diags
	}

	if err != nil {
		return sdkdiag.AppendErrorf(diags, "reading EBS Volume (%s): %s", d.Id(), err)
	}

	// A datafy volume is owned by Datafy as part of the volume it replaces; managing it on its
	// own would let Terraform modify or delete a piece of that volume.
	if importing && datafy.IsManagedByDatafy(volume.Tags) {
		return sdkdiag.AppendErrorf(diags, "can't import EBS Volume (%s): it is a datafy volume, import the EBS Volume it replaces (%s) instead", d.Id(), datafy.GetSourceVolumeId(volume.Tags))
	}

	resourceEBSVolumeFlatten(ctx, meta, volume, d)

	return diags
}

// resourceEBSVolumeFlatten sets d from volume, with the ARN naming d.Id().
func resourceEBSVolumeFlatten(ctx context.Context, meta interface{}, volume *ec2.Volume, d *schema.ResourceData) {
	snapshotId := volume.SnapshotId
	if dsnapId := datafy.GetRestoredFromSnapshotId(volume.Tags); dsnapId != "" {
		snapshotId = aws.String(dsnapId)
	}

	arn := arn.ARN{
		Partition: meta.(*conns.AWSClient).Partition,
		Service:   ec2.ServiceName,
		Region:    meta.(*conns.AWSClient).Region,
		AccountID: meta.(*conns.AWSClient).AccountID,
		Resource:  fmt.Sprintf("volume/%s", d.Id()),
	}
	d.Set("arn", arn.String())
	d.Set("availability_zone", volume.AvailabilityZone)
	d.Set("encrypted", volume.Encrypted)
	d.Set("iops", volume.Iops)
	d.Set("kms_key_id", volume.KmsKeyId)
	d.Set("multi_attach_enabled", volume.MultiAttachEnabled)
	d.Set("outpost_arn", volume.OutpostArn)
	d.Set("size", volume.Size)
	d.Set("snapshot_id", snapshotId)
	d.Set("throughput", volume.Throughput)
	d.Set("type", volume.VolumeType)

	SetTagsOut(ctx, datafy.RemoveDatafyTags(volume.Tags))
}

func resourceEBSVolumeUpdate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	var diags diag.Diagnostics
	conn := meta.(*conns.AWSClient).EC2Conn()

	// The datafy attributes have no volume-modification semantics: the only change that
	// reaches Update is their removal on offboarding, which only rewrites state.
	if d.HasChangesExcept(append([]string{"tags", "tags_all"}, datafyModeAttrs...)...) {
		// once the volume is managed, datafy has control on the volume, and it can't be updated via terraform.
		// if it was replaced (new source due to undatafy), so we set the new id and the volume properties to the state
		// and give back control to terraform
		dc := meta.(*conns.AWSClient).DatafyClient()
		if datafyVolume, err := dc.GetVolume(ctx, d.Id()); err == nil {
			if datafyVolume.IsManaged {
				var sizeGb, iops, throughput *int32
				var cmpAttr, oldValue, newValue string
				if d.HasChange("iops") {
					oldVal, newVal := d.GetChange("iops")
					oldValue = strconv.Itoa(oldVal.(int))
					newValue = strconv.Itoa(newVal.(int))
					iops = aws.Int32(int32(newVal.(int)))
					cmpAttr = "iops"
				}
				if d.HasChange("throughput") {
					oldVal, newVal := d.GetChange("throughput")
					oldValue = strconv.Itoa(oldVal.(int))
					newValue = strconv.Itoa(newVal.(int))
					throughput = aws.Int32(int32(newVal.(int)))
					cmpAttr = "throughput"
				}
				if d.HasChange("size") {
					oldVal, newVal := d.GetChange("size")
					oldValue = strconv.Itoa(oldVal.(int))
					newValue = strconv.Itoa(newVal.(int))
					sizeGb = aws.Int32(int32(newVal.(int)))
					cmpAttr = "size"
				}
				if sizeGb == nil && iops == nil && throughput == nil {
					return append(diags, resourceEBSVolumeRead(ctx, d, meta)...)
				}
				if err := dc.ModifyVolume(ctx, d.Id(), datafy.ModifyVolumeRequest{SizeGb: sizeGb, Iops: iops, Throughput: throughput}); err != nil {
					return sdkdiag.AppendErrorf(diags, "modifying datafied EBS Volume (%s): %s", d.Id(), err)
				}
				if err := waitDatafyVolumeModified(ctx, dc, d.Id(), cmpAttr, oldValue, newValue, d.Timeout(schema.TimeoutUpdate)); err != nil {
					return sdkdiag.AppendErrorf(diags, "waiting for datafied EBS Volume (%s) modification: %s", d.Id(), err)
				}
				return append(diags, resourceEBSVolumeRead(ctx, d, meta)...)
			}
			if datafyVolume.ReplacedBy != "" {
				diags = sdkdiag.AppendWarningf(diags, "new EBS Volume (%s) has been created to replace the undatafied EBS Volume (%s)", datafyVolume.ReplacedBy, d.Id())

				d.SetId(datafyVolume.ReplacedBy)
				if diags := resourceEBSVolumeRead(ctx, d, meta); diags.HasError() {
					return diags
				}

				return resourceEBSVolumeUpdate(ctx, d, meta)
			}
		} else if !datafy.NotFound(err) {
			return sdkdiag.AppendErrorf(diags, "modifying EBS Volume (%s): %s", d.Id(), err)
		}

		input := &ec2.ModifyVolumeInput{
			VolumeId: aws.String(d.Id()),
		}

		if d.HasChange("iops") {
			input.Iops = aws.Int64(int64(d.Get("iops").(int)))
		}

		if d.HasChange("size") {
			input.Size = aws.Int64(int64(d.Get("size").(int)))
		}

		// "If no throughput value is specified, the existing value is retained."
		// Not currently correct, so always specify any non-zero throughput value.
		// Throughput is valid only for gp3 volumes.
		if v := d.Get("throughput").(int); v > 0 && d.Get("type").(string) == ec2.VolumeTypeGp3 {
			input.Throughput = aws.Int64(int64(v))
		}

		if d.HasChange("type") {
			volumeType := d.Get("type").(string)
			input.VolumeType = aws.String(volumeType)

			// Get Iops value because in the ec2.ModifyVolumeInput API,
			// if you change the volume type to io1, io2, or gp3, the default is 3,000.
			// https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVolume.html
			if volumeType == ec2.VolumeTypeIo1 || volumeType == ec2.VolumeTypeIo2 || volumeType == ec2.VolumeTypeGp3 {
				input.Iops = aws.Int64(int64(d.Get("iops").(int)))
			}
		}

		_, err := conn.ModifyVolumeWithContext(ctx, input)

		if err != nil {
			return sdkdiag.AppendErrorf(diags, "modifying EBS Volume (%s): %s", d.Id(), err)
		}

		if _, err := WaitVolumeUpdated(ctx, conn, d.Id(), d.Timeout(schema.TimeoutUpdate)); err != nil {
			return sdkdiag.AppendErrorf(diags, "waiting for EBS Volume (%s) update: %s", d.Id(), err)
		}
	}

	return append(diags, resourceEBSVolumeRead(ctx, d, meta)...)
}

func resourceEBSVolumeDelete(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	var diags diag.Diagnostics
	conn := meta.(*conns.AWSClient).EC2Conn()

	volumesIDs := []string{d.Id()}

	// once the volume is managed, datafy has control on the volume, and it can't be deleted via terraform
	// the call must go via datafy api - that will also create the snapshot if needed.
	// if it was replaced, set the new id to the state and give back control to terraform
	dc := meta.(*conns.AWSClient).DatafyClient()
	if datafyVolume, err := dc.GetVolume(ctx, d.Id()); err == nil {
		if datafyVolume.IsManaged {
			dvo, err := conn.DescribeVolumes(datafy.DescribeDatafiedVolumesInput(d.Id()))
			if err != nil {
				return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s): %s", d.Id(), err)
			} else if len(dvo.Volumes) == 0 {
				return sdkdiag.AppendErrorf(diags, "can't find datafy volumes of EBS volume (%s)", d.Id())
			}

			if !datafyVolume.HasSource {
				volumesIDs = make([]string, 0, len(dvo.Volumes))
			}
			for _, volume := range dvo.Volumes {
				volumesIDs = append(volumesIDs, aws.StringValue(volume.VolumeId))
			}
		}
		if datafyVolume.ReplacedBy != "" {
			diags = sdkdiag.AppendWarningf(diags, "new EBS Volume (%s) has been created to replace the undatafied EBS Volume (%s)", datafyVolume.ReplacedBy, d.Id())

			d.SetId(datafyVolume.ReplacedBy)
			return resourceEBSVolumeDelete(ctx, d, meta)
		}
	} else if !datafy.NotFound(err) {
		return sdkdiag.AppendErrorf(diags, "deleting EBS Volume (%s): %s", d.Id(), err)
	}

	if d.Get("final_snapshot").(bool) {
		input := &ec2.CreateSnapshotInput{
			TagSpecifications: tagSpecificationsFromMap(ctx, d.Get("tags_all").(map[string]interface{}), ec2.ResourceTypeSnapshot),
			VolumeId:          aws.String(d.Id()),
		}

		log.Printf("[DEBUG] Creating EBS Snapshot: %s", input)
		outputRaw, err := tfresource.RetryWhenAWSErrMessageContains(ctx, 1*time.Minute,
			func() (interface{}, error) {
				return conn.CreateSnapshotWithContext(ctx, input)
			},
			errCodeSnapshotCreationPerVolumeRateExceeded, "The maximum per volume CreateSnapshot request rate has been exceeded")

		if err != nil {
			return sdkdiag.AppendErrorf(diags, "creating EBS Snapshot (%s): %s", d.Id(), err)
		}

		snapshotID := aws.StringValue(outputRaw.(*ec2.Snapshot).SnapshotId)

		_, err = tfresource.RetryWhenAWSErrCodeEquals(ctx, d.Timeout(schema.TimeoutDelete),
			func() (interface{}, error) {
				return nil, conn.WaitUntilSnapshotCompletedWithContext(ctx, &ec2.DescribeSnapshotsInput{
					SnapshotIds: aws.StringSlice([]string{snapshotID}),
				})
			},
			errCodeResourceNotReady)

		if err != nil {
			return sdkdiag.AppendErrorf(diags, "waiting for EBS Snapshot (%s) create: %s", snapshotID, err)
		}
	}

	timeout := d.Timeout(schema.TimeoutDelete)

	if len(volumesIDs) == 1 {
		if err := deleteEBSVolume(ctx, conn, volumesIDs[0], timeout); err != nil {
			return sdkdiag.AppendFromErr(diags, err)
		}
		return diags
	}

	sourceID := d.Id()
	errs := make([]error, len(volumesIDs))
	var g errgroup.Group
	g.SetLimit(maxConcurrentVolumeDeletes)
	for i, vid := range volumesIDs {
		i, vid := i, vid
		g.Go(func() error {
			if err := deleteEBSVolume(ctx, conn, vid, timeout); err != nil {
				errs[i] = fmt.Errorf("datafy volume of EBS Volume (%s): %w", sourceID, err)
			}
			return nil
		})
	}
	_ = g.Wait()

	for _, err := range errs {
		if err != nil {
			diags = sdkdiag.AppendFromErr(diags, err)
		}
	}

	return diags
}

// maxConcurrentVolumeDeletes bounds parallel DeleteVolume calls per resource.
const maxConcurrentVolumeDeletes = 8

// deleteEBSVolume deletes a single volume and waits for it to disappear.
// A volume that no longer exists is treated as deleted.
func deleteEBSVolume(ctx context.Context, conn *ec2.EC2, vid string, timeout time.Duration) error {
	log.Printf("[DEBUG] Deleting EBS Volume: %s", vid)

	_, err := tfresource.RetryWhenAWSErrCodeEquals(ctx, timeout,
		func() (interface{}, error) {
			return conn.DeleteVolumeWithContext(ctx, &ec2.DeleteVolumeInput{
				VolumeId: aws.String(vid),
			})
		},
		errCodeVolumeInUse)
	if tfawserr.ErrCodeEquals(err, errCodeInvalidVolumeNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting EBS Volume (%s): %w", vid, err)
	}

	if _, err := WaitVolumeDeleted(ctx, conn, vid, timeout); err != nil {
		return fmt.Errorf("waiting for EBS Volume (%s) delete: %w", vid, err)
	}
	return nil
}

// Overridable in tests to avoid 30s/10s waits.
var (
	datafyVolumeModifiedDelay      = 10 * time.Second
	datafyVolumeModifiedMinTimeout = 10 * time.Second
)

// datafyOutpostARN returns the outpost ARN of a datafy volume with the datafy volume's ID
// replaced by sourceVolumeId, the ID of the volume it replaces, or nil if it has none.
func datafyOutpostARN(volume *ec2.Volume, sourceVolumeId string) *string {
	if volume.OutpostArn == nil {
		return nil
	}

	outpostArn := strings.ReplaceAll(aws.StringValue(volume.OutpostArn), aws.StringValue(volume.VolumeId), sourceVolumeId)
	return &outpostArn
}

func waitDatafyVolumeModified(ctx context.Context, dc datafy.Client, id string, attr string, oldValue string, newValue string, timeout time.Duration) error {
	stateConf := &retry.StateChangeConf{
		Pending: []string{oldValue},
		Target:  []string{newValue},
		Refresh: func() (any, string, error) {
			if attr != "size" && attr != "iops" && attr != "throughput" {
				return nil, "", fmt.Errorf("unsupported attribute: %s", attr)
			}
			volume, err := dc.GetVolume(ctx, id)
			if err != nil {
				return nil, "", err
			}
			switch attr {
			case "size":
				return volume, strconv.Itoa(int(*volume.Size)), nil
			case "iops":
				return volume, strconv.Itoa(int(*volume.Iops)), nil
			case "throughput":
				return volume, strconv.Itoa(int(*volume.Throughput)), nil
			default:
				return nil, "", fmt.Errorf("unsupported attribute: %s", attr)
			}
		},
		Timeout:    timeout,
		Delay:      datafyVolumeModifiedDelay,
		MinTimeout: datafyVolumeModifiedMinTimeout,
	}
	_, err := stateConf.WaitForStateContext(ctx)
	return err
}

// resourceDatafyEBSVolumeCustomizeDiff holds every Datafy rule the EBS volume has, so
// resourceEBSVolumeCustomizeDiff stays the upstream function and a rebase touches neither.
func resourceDatafyEBSVolumeCustomizeDiff(ctx context.Context, diff *schema.ResourceDiff, meta interface{}) error {
	autoscaling := diff.Get(datafy.AttrAutoscaling).(bool)
	performance := diff.Get(datafy.AttrPerformance).(bool)

	// Datafy owns the volume type of its volumes (always gp3), so `type` must be set to gp3.
	if diff.Id() == "" && (autoscaling || performance) && diff.Get("type").(string) != ec2.VolumeTypeGp3 {
		return fmt.Errorf("`%s` must be set to %q when `%s` or `%s` is true", "type", ec2.VolumeTypeGp3,
			datafy.AttrAutoscaling, datafy.AttrPerformance)
	}

	// The datafy attributes are immutable once the volume exists: they can't be set, unset or
	// changed. Two config changes are allowed: removing one once the volume is no longer
	// datafied (offboarding), and stating one that state does not carry but the datafied volume
	// has, as Datafy reports it (a volume datafied outside Terraform, or one from a provider
	// version that predates the attribute). Raw values are used because with no schema default
	// an omitted attribute produces no plan diff.
	if diff.Id() != "" {
		if rawState, rawConfig := diff.GetRawState(), diff.GetRawConfig(); !rawState.IsNull() && !rawConfig.IsNull() {
			// Whether the volume is datafied is one question however many attributes ask it,
			// and it is only asked at all when one of them is being added or removed — so the
			// lookup is both lazy and made once.
			var (
				volumeOnce sync.Once
				volume     *datafy.Volume
				volumeErr  error
			)
			getVolume := func() (*datafy.Volume, error) {
				volumeOnce.Do(func() {
					volume, volumeErr = meta.(*conns.AWSClient).DatafyClient().GetVolume(ctx, diff.Id())
				})
				return volume, volumeErr
			}

			for _, attr := range datafyModeAttrs {
				// HasAttribute guards keep this working when the attribute is absent from
				// the schema (like in the vanilla AWS provider).
				if !rawState.Type().HasAttribute(attr) || !rawConfig.Type().HasAttribute(attr) {
					continue
				}

				stateVal := rawState.GetAttr(attr)
				configVal := rawConfig.GetAttr(attr)
				switch {
				// Stating a setting that state does not carry records what the volume has, when
				// Datafy reports the volume has it. Anything else is a change.
				case configVal.IsKnown() && datafyAttrIsSet(configVal) && !datafyAttrIsSet(stateVal):
					datafyVolume, err := getVolume()
					if err != nil && !datafy.NotFound(err) {
						return fmt.Errorf("reading datafy EBS Volume (%s): %w", diff.Id(), err)
					}
					if err != nil || !datafyVolume.IsManaged || !datafyModeHas(datafyVolume.Mode, attr, configVal) {
						return fmt.Errorf("changing `%s` of an existing EBS Volume (%s) is not allowed", attr, diff.Id())
					}
				// Writing a zero value where there is nothing set is not a change: a volume
				// that predates an attribute holds null for it, and one the configuration
				// never held holds the zero, so neither side carries a setting.
				case configVal.IsKnown() && !configVal.IsNull() && !configVal.RawEquals(stateVal) &&
					(datafyAttrIsSet(configVal) || datafyAttrIsSet(stateVal)):
					return fmt.Errorf("changing `%s` of an existing EBS Volume (%s) is not allowed", attr, diff.Id())
				// A removal is only a withdrawal when the attribute carried a setting. The
				// legacy SDK stores the zero value for one the configuration never held, so
				// on a volume with no performance array — or on a plain EBS volume, which
				// holds the zero for all three — that zero is nobody's setting to give up,
				// and reading it as one fails every plan they make.
				case configVal.IsNull() && datafyAttrIsSet(stateVal):
					if datafyVolume, err := getVolume(); err == nil && datafyVolume.IsManaged {
						return fmt.Errorf("removing `%s` from EBS Volume (%s) is not allowed while the volume is datafied", attr, diff.Id())
					}
					// Offboarding: the removal is allowed to apply. The legacy SDK writes the
					// zero value, so the attribute ends up empty or 0 in state.
				}
			}
		}
	}

	// A value interpolated from elsewhere is unknown during plan and reads back as the zero,
	// which is indistinguishable from unset; Create settles the pair once both are known.
	if rawConfig := diff.GetRawConfig(); !datafyAttrsUnknown(rawConfig) {
		tier := diff.Get(datafy.AttrPerformanceTier).(int)
		if err := validateDatafyPerformance(performance, tier); err != nil {
			return err
		}

		// Only a configured throughput is checked; a computed one is whatever AWS or Datafy reports.
		if !rawConfig.IsNull() {
			if v := rawConfig.GetAttr("throughput"); v.IsKnown() && !v.IsNull() {
				throughput, _ := v.AsBigFloat().Int64()
				if err := validateDatafyThroughput(int(throughput), performance, tier); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// datafyModeHas reports whether mode, the array shape Datafy reports for a volume, has the
// setting v states for attr, one of datafyModeAttrs. v must be known and set. A nil mode has no
// setting.
func datafyModeHas(mode *datafy.Mode, attr string, v cty.Value) bool {
	if mode == nil {
		return false
	}

	switch attr {
	case datafy.AttrAutoscaling:
		return v.True() == mode.Autoscaler
	case datafy.AttrPerformance:
		return v.True() == mode.Performance
	case datafy.AttrPerformanceTier:
		tier, _ := v.AsBigFloat().Int64()
		return tier == int64(mode.ArraySize)
	}

	return false
}

// validateDatafyPerformance checks the performance flag against the tier. An array is what
// performance optimization IS, so neither attribute means anything without the other. Datafy
// sizes the array and resolves what the volume's performance means at that size — none of that
// arithmetic is repeated here.
func validateDatafyPerformance(performance bool, tier int) error {
	switch {
	case tier > 0 && !performance:
		return fmt.Errorf("`%s` is only valid when `%s` is true", datafy.AttrPerformanceTier, datafy.AttrPerformance)
	case tier == 0 && performance:
		return fmt.Errorf("`%s` must be set when `%s` is true", datafy.AttrPerformanceTier, datafy.AttrPerformance)
	}

	return nil
}

// datafyAttrsUnknown reports whether the configuration states a datafy attribute whose value is
// not resolved yet.
func datafyAttrsUnknown(rawConfig cty.Value) bool {
	if rawConfig.IsNull() {
		return false
	}

	for _, attr := range datafyModeAttrs {
		if !rawConfig.Type().HasAttribute(attr) {
			continue
		}
		if v := rawConfig.GetAttr(attr); !v.IsNull() && !v.IsKnown() {
			return true
		}
	}

	return false
}

// validateDatafyThroughput checks a throughput, in MiB/s, against one gp3 volume's range of
// 125-1000. With performance on, the throughput is the total across the tier's volumes, so the
// maximum is tier times one volume's.
func validateDatafyThroughput(throughput int, performance bool, tier int) error {
	minThroughput, maxThroughput := 125, 1000
	if performance && tier > 0 {
		maxThroughput *= tier
	}

	if throughput < minThroughput || throughput > maxThroughput {
		return fmt.Errorf("expected %s to be in the range (%d - %d), got %d", "throughput",
			minThroughput, maxThroughput, throughput)
	}

	return nil
}

// datafyAttrIsSet reports whether a raw state value carries an active datafy setting. The
// legacy SDK cannot store null for a primitive, so an attribute the configuration never held
// reads back as the zero value — indistinguishable from one nobody asked for, and not a
// setting whose removal has anything to undo.
func datafyAttrIsSet(v cty.Value) bool {
	if v.IsNull() || !v.IsKnown() {
		return false
	}

	switch v.Type() {
	case cty.Bool:
		return v.True()
	case cty.Number:
		n, _ := v.AsBigFloat().Float64()
		return n > 0
	}

	return false
}

func resourceEBSVolumeCustomizeDiff(_ context.Context, diff *schema.ResourceDiff, meta interface{}) error {
	iops := diff.Get("iops").(int)
	multiAttachEnabled := diff.Get("multi_attach_enabled").(bool)
	throughput := diff.Get("throughput").(int)
	volumeType := diff.Get("type").(string)

	if diff.Id() == "" {
		// Create.

		// Iops is required for io1 and io2 volumes.
		// The default for gp3 volumes is 3,000 IOPS.
		// This parameter is not supported for gp2, st1, sc1, or standard volumes.
		// Hard validation in place to return an error if IOPs are provided
		// for an unsupported storage type.
		// Reference: https://github.com/hashicorp/terraform-provider-aws/issues/12667
		switch volumeType {
		case ec2.VolumeTypeIo1, ec2.VolumeTypeIo2:
			if iops == 0 {
				return fmt.Errorf("'iops' must be set when 'type' is '%s'", volumeType)
			}

		case ec2.VolumeTypeGp3:

		default:
			if iops != 0 {
				return fmt.Errorf("'iops' must not be set when 'type' is '%s'", volumeType)
			}
		}

		// MultiAttachEnabled is supported with io1 & io2 volumes only.
		if multiAttachEnabled && volumeType != ec2.VolumeTypeIo1 && volumeType != ec2.VolumeTypeIo2 {
			return fmt.Errorf("'multi_attach_enabled' must not be set when 'type' is '%s'", volumeType)
		}

		// Throughput is valid only for gp3 volumes.
		if throughput > 0 && volumeType != ec2.VolumeTypeGp3 {
			return fmt.Errorf("'throughput' must not be set when 'type' is '%s'", volumeType)
		}
	} else {
		// Update.

		// Setting 'iops = 0' is a no-op if the volume type does not require Iops to be specified.
		if diff.HasChange("iops") && volumeType != ec2.VolumeTypeIo1 && volumeType != ec2.VolumeTypeIo2 && volumeType != ec2.VolumeTypeGp3 && iops == 0 {
			return diff.Clear("iops")
		}
	}

	return nil
}
