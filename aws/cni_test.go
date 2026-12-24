package aws

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2Types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/kube-ingress-aws-controller/aws/fake"
	"github.com/zalando-incubator/kube-ingress-aws-controller/problem"
)

func TestCNITargetPortReconciliation(t *testing.T) {
	target := func(ip string, port int32) elbv2Types.TargetDescription {
		return elbv2Types.TargetDescription{Id: aws.String(ip), Port: aws.Int32(port)}
	}
	first := target("192.0.2.1", 8080)
	second := target("192.0.2.1", 8081)
	obsolete := target("192.0.2.1", 8082)
	otherPod := target("192.0.2.2", 8083)
	lostName := target("192.0.2.3", 8084)
	for _, test := range []struct {
		name         string
		registered   []elbv2Types.TargetDescription
		endpoints    []CNIEndpoint
		wantRegister []elbv2Types.TargetDescription
		wantRemove   []elbv2Types.TargetDescription
	}{
		{
			name:         "register distinct ports on the same IP and on different Pods",
			endpoints:    []CNIEndpoint{{"192.0.2.1", 8080}, {"192.0.2.1", 8081}, {"192.0.2.1", 8081}, {"192.0.2.2", 8083}, {"192.0.2.3", 0}},
			wantRegister: []elbv2Types.TargetDescription{first, second, otherPod},
		},
		{
			name:         "replace only stale ports and remove a target whose Pod lost the name",
			registered:   []elbv2Types.TargetDescription{first, obsolete, otherPod, lostName},
			endpoints:    []CNIEndpoint{{"192.0.2.1", 8080}, {"192.0.2.1", 8081}, {"192.0.2.3", 0}},
			wantRegister: []elbv2Types.TargetDescription{second},
			wantRemove:   []elbv2Types.TargetDescription{obsolete, otherPod, lostName},
		},
		{
			name:       "no Pods removes every target including different ports on the same IP",
			registered: []elbv2Types.TargetDescription{first, second, otherPod},
			endpoints:  []CNIEndpoint{},
			wantRemove: []elbv2Types.TargetDescription{first, second, otherPod},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			health := &elbv2.DescribeTargetHealthOutput{}
			for _, desc := range test.registered {
				health.TargetHealthDescriptions = append(health.TargetHealthDescriptions, elbv2Types.TargetHealthDescription{Target: &desc})
			}
			m := &fake.ELBv2Client{Outputs: fake.ELBv2Outputs{
				DescribeTargetHealth: fake.R(health, nil),
				RegisterTargets:      fake.R(fake.MockRTOutput(), nil),
				DeregisterTargets:    fake.R(fake.MockDeregisterTargetsOutput(), nil),
			}}
			a := &Adapter{elbv2: m}
			group := CNITargetGroup{ARN: "main", DefaultPort: 9999, UseNamedPort: true}
			require.NoError(t, a.SetTargetsOnCNITargetGroups(context.Background(), test.endpoints, []CNITargetGroup{group}))
			if test.wantRegister == nil {
				require.Empty(t, m.Rtinputs)
			} else {
				require.Equal(t, []*elbv2.RegisterTargetsInput{{TargetGroupArn: aws.String(group.ARN), Targets: test.wantRegister}}, m.Rtinputs)
			}
			if test.wantRemove == nil {
				require.Empty(t, m.Dtinputs)
			} else {
				require.Equal(t, []*elbv2.DeregisterTargetsInput{{TargetGroupArn: aws.String(group.ARN), Targets: test.wantRemove}}, m.Dtinputs)
			}
		})
	}
}

func TestCNISeparateNumericHTTPGroup(t *testing.T) {
	for _, lbType := range []string{LoadBalancerTypeApplication, LoadBalancerTypeNetwork} {
		t.Run(lbType, func(t *testing.T) {
			ctx := context.Background()
			m := &fake.ELBv2Client{Outputs: fake.ELBv2Outputs{
				DescribeTargetGroups: fake.R(&elbv2.DescribeTargetGroupsOutput{TargetGroups: []elbv2Types.TargetGroup{
					{TargetGroupArn: aws.String("main"), TargetType: elbv2Types.TargetTypeEnumIp, Port: aws.Int32(9999)},
					{TargetGroupArn: aws.String("http"), TargetType: elbv2Types.TargetTypeEnumIp, Port: aws.Int32(9999)},
				}}, nil),
				DescribeTargetHealth: fake.R(&elbv2.DescribeTargetHealthOutput{}, nil),
				RegisterTargets:      fake.R(fake.MockRTOutput(), nil),
			}}
			cf := &fake.CFClient{Outputs: fake.CFOutputs{CreateStack: fake.R(fake.MockCSOutput("stack"), nil)}}
			a := (&Adapter{elbv2: m, cloudformation: cf, manifest: &manifest{clusterID: "test"}, TargetCNI: &TargetCNIconfig{
				TargetGroupCh: make(chan []CNITargetGroup, 1),
			}}).WithTargetAccessMode(TargetAccessModeAWSCNI).WithTargetPortName("web").WithTargetPort(9999).
				WithALBHTTPTargetPort(9999).WithNLBHTTPTargetPort(9999).WithNLBHTTPEnabled(true).
				WithSslPolicy(DefaultSslPolicy).WithAlpnPolicy(DefaultAlpnPolicy).WithHealthCheckPort(9000)

			_, err := a.CreateStack(ctx, nil, "", "", "", "", "", "", nil, lbType, false, false, "", false)
			require.NoError(t, err)
			require.Contains(t, cf.GetTemplateCreationHistory()[0], outputHTTPTargetGroupARN)
			params := convertStackParameters(cf.GetParamCreationHistory()[0])
			require.Equal(t, "9999", params[parameterTargetGroupTargetPortParameter])
			require.Equal(t, "9999", params[parameterTargetGroupHTTPTargetPortParameter])
			require.Equal(t, "9000", params[parameterTargetGroupHealthCheckPortParameter])

			stack := &Stack{LoadBalancerType: lbType, TargetGroupARNs: []string{"main"}}
			require.True(t, a.NeedsSeparateHTTPTargetGroup(stack))
			problems := &problem.List{}
			a.UpdateTargetGroupsAndAutoScalingGroups(ctx, []*Stack{stack}, problems)
			require.Empty(t, problems.Errors())
			require.Equal(t, []CNITargetGroup{{ARN: "main", DefaultPort: 9999}}, <-a.TargetCNI.TargetGroupCh)

			stack.TargetGroupARNs = append(stack.TargetGroupARNs, "http")
			stack.httpTargetGroupARN = "http"
			require.False(t, a.NeedsSeparateHTTPTargetGroup(stack))
			a.UpdateTargetGroupsAndAutoScalingGroups(ctx, []*Stack{stack}, problems)
			require.Empty(t, problems.Errors())
			groups := <-a.TargetCNI.TargetGroupCh
			require.NoError(t, a.SetTargetsOnCNITargetGroups(ctx, []CNIEndpoint{{"192.0.2.1", 8080}, {"192.0.2.2", 0}}, groups))
			require.Equal(t, []*elbv2.RegisterTargetsInput{
				{TargetGroupArn: aws.String("main"), Targets: []elbv2Types.TargetDescription{{Id: aws.String("192.0.2.1"), Port: aws.Int32(8080)}}},
				{TargetGroupArn: aws.String("http"), Targets: []elbv2Types.TargetDescription{{Id: aws.String("192.0.2.1")}, {Id: aws.String("192.0.2.2")}}},
			}, m.Rtinputs)
		})
	}
}
