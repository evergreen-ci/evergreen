package cloud

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/testutil"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetManager(t *testing.T) {
	ctx := t.Context()
	env := testutil.NewEnvironment(ctx, t)

	Convey("GetManager() should return non-nil for all valid provider names", t, func() {

		Convey("Static should be returned for static provider name", func() {
			mgrOpts := ManagerOpts{Provider: evergreen.ProviderNameStatic}
			cloudMgr, err := GetManager(ctx, env, mgrOpts)
			So(cloudMgr, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(cloudMgr, ShouldHaveSameTypeAs, &staticManager{})
		})

		Convey("Mock should be returned for mock provider name", func() {
			mgrOpts := ManagerOpts{Provider: evergreen.ProviderNameMock}
			cloudMgr, err := GetManager(ctx, env, mgrOpts)
			So(cloudMgr, ShouldNotBeNil)
			So(err, ShouldBeNil)
			So(cloudMgr, ShouldHaveSameTypeAs, &mockManager{})
		})

		Convey("Invalid provider names should return nil with err", func() {
			mgrOpts := ManagerOpts{Provider: "bogus"}
			cloudMgr, err := GetManager(ctx, env, mgrOpts)
			So(cloudMgr, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})
	})

}

func TestInstanceIDManagerImplementations(t *testing.T) {
	assert.Implements(t, (*InstanceIDManager)(nil), &ec2FleetManager{})
	assert.Implements(t, (*InstanceIDManager)(nil), &mockManager{})
}

func TestConvertContainerManager(t *testing.T) {
	assert := assert.New(t)

	m1 := &dockerManager{}
	m2 := &staticManager{}

	cm1, err := ConvertContainerManager(m1)
	assert.NoError(err)
	assert.IsType(&dockerManager{}, cm1)

	cm2, err := ConvertContainerManager(m2)
	assert.Error(err)
	assert.Nil(cm2)
}

func TestCheckInstanceTypeDistinguishesUnavailableTypesFromAWSFailures(t *testing.T) {
	client := &awsClientMock{DescribeInstanceTypeOfferingsOutput: &ec2.DescribeInstanceTypeOfferingsOutput{}}
	ec2Mgr := &ec2Manager{EC2ManagerOptions: &EC2ManagerOptions{client: client}}
	fleetMgr := &ec2FleetManager{EC2FleetManagerOptions: &EC2FleetManagerOptions{client: client}}
	for name, check := range map[string]func(context.Context, string) error{
		"EC2":   ec2Mgr.CheckInstanceType,
		"Fleet": fleetMgr.CheckInstanceType,
	} {
		t.Run(name, func(t *testing.T) {
			client.DescribeInstanceTypeOfferingsError = nil
			var invalid ValidationError
			require.ErrorAs(t, check(t.Context(), "unavailable"), &invalid)

			client.DescribeInstanceTypeOfferingsError = assert.AnError
			err := check(t.Context(), "unavailable")
			require.ErrorIs(t, err, assert.AnError)
			assert.NotErrorAs(t, err, &invalid)
		})
	}
}

func TestCheckVolumeLimitDistinguishesExceededQuotaFromLookupFailure(t *testing.T) {
	var invalid ValidationError
	require.ErrorAs(t, CheckVolumeLimitExceeded(t.Context(), "quota-test", 2, 1), &invalid)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := CheckVolumeLimitExceeded(ctx, "quota-test", 2, 1)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorAs(t, err, &invalid)
}
