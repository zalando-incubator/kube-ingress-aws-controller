package aws

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2Types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	log "github.com/sirupsen/logrus"
)

// CNIEndpoint is a Pod IP and its resolved named port. Port is zero if no port
// was resolved; the IP remains eligible for groups that use a numeric port.
type CNIEndpoint struct {
	IP   string
	Port int32
}

// CNITargetGroup describes how a managed IP target group gets its target ports.
type CNITargetGroup struct {
	ARN          string
	DefaultPort  int32
	UseNamedPort bool
}

// SetTargetsOnCNITargetGroups reconciles IP targets by both address and port.
func (a *Adapter) SetTargetsOnCNITargetGroups(ctx context.Context, endpoints []CNIEndpoint, groups []CNITargetGroup) error {
	var errs []error
	for _, group := range groups {
		if err := a.setCNITargets(ctx, endpoints, group); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *Adapter) setCNITargets(ctx context.Context, endpoints []CNIEndpoint, group CNITargetGroup) error {
	health, err := a.elbv2.DescribeTargetHealth(ctx, &elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(group.ARN)})
	if err != nil {
		return fmt.Errorf("unable to describe target health for CNI group %s: %w", group.ARN, err)
	}

	registered := make(map[CNIEndpoint]struct{}, len(health.TargetHealthDescriptions))
	identity := func(target *elbv2Types.TargetDescription) CNIEndpoint {
		port := group.DefaultPort
		if target.Port != nil {
			port = *target.Port
		}
		return CNIEndpoint{IP: aws.ToString(target.Id), Port: port}
	}
	for _, target := range health.TargetHealthDescriptions {
		if target.Target != nil && (target.TargetHealth == nil || target.TargetHealth.State != elbv2Types.TargetHealthStateEnumDraining) {
			registered[identity(target.Target)] = struct{}{}
		}
	}

	desired := make(map[CNIEndpoint]struct{}, len(endpoints))
	var toRegister []elbv2Types.TargetDescription
	for _, endpoint := range endpoints {
		target := elbv2Types.TargetDescription{Id: aws.String(endpoint.IP)}
		if group.UseNamedPort {
			if endpoint.Port == 0 {
				continue
			}
			target.Port = aws.Int32(endpoint.Port)
		} else {
			// Omit Port for numeric groups to use the group default, as before.
			endpoint.Port = group.DefaultPort
		}
		if _, exists := desired[endpoint]; exists {
			continue
		}
		desired[endpoint] = struct{}{}
		if _, exists := registered[endpoint]; !exists {
			toRegister = append(toRegister, target)
		}
	}

	var toDeregister []elbv2Types.TargetDescription
	for _, target := range health.TargetHealthDescriptions {
		if target.Target == nil {
			continue
		}
		endpoint := identity(target.Target)
		if _, wanted := desired[endpoint]; wanted {
			continue
		}
		if _, exists := registered[endpoint]; exists {
			toDeregister = append(toDeregister, *target.Target)
			delete(registered, endpoint)
		}
	}

	if len(toRegister) > 0 {
		log.Infof("Registering CNI targets in %s: %v", group.ARN, toRegister)
		if _, err := a.elbv2.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{TargetGroupArn: aws.String(group.ARN), Targets: toRegister}); err != nil {
			return fmt.Errorf("unable to register CNI targets in %s: %w", group.ARN, err)
		}
	}
	if len(toDeregister) > 0 {
		log.Infof("Deregistering CNI targets from %s: %v", group.ARN, toDeregister)
		if _, err := a.elbv2.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{TargetGroupArn: aws.String(group.ARN), Targets: toDeregister}); err != nil {
			return fmt.Errorf("unable to deregister CNI targets from %s: %w", group.ARN, err)
		}
	}
	return nil
}
