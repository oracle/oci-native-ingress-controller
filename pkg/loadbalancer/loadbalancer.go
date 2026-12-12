/*
 *
 * * OCI Native Ingress Controller
 * *
 * * Copyright (c) 2023 Oracle America, Inc. and its affiliates.
 * * Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 *
 */

package loadbalancer

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/loadbalancer"
	"github.com/oracle/oci-native-ingress-controller/pkg/exception"
	"github.com/oracle/oci-native-ingress-controller/pkg/oci/client"
	"github.com/oracle/oci-native-ingress-controller/pkg/tlspolicy"
	"github.com/oracle/oci-native-ingress-controller/pkg/util"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

type LbCacheObj struct {
	LB   *loadbalancer.LoadBalancer
	Age  time.Time
	ETag string
}

type LoadBalancerClient struct {
	LbClient client.LoadBalancerInterface

	Mu            sync.Mutex
	Cache         map[string]*LbCacheObj
	mutationLocks keyedMutex
}

const multiCertificateCapabilityErrorMessage = "OCI Load Balancer multi-certificate listeners may not be supported in this tenancy or region; verify enablement or use one certificate"

type multiCertificateCapabilityError struct {
	cause error
}

func (e *multiCertificateCapabilityError) Error() string {
	return multiCertificateCapabilityErrorMessage
}

func (e *multiCertificateCapabilityError) Unwrap() error {
	return e.cause
}

func New(lbClient *loadbalancer.LoadBalancerClient) *LoadBalancerClient {
	return &LoadBalancerClient{
		LbClient: client.NewLoadBalancerClient(lbClient),
		Cache:    map[string]*LbCacheObj{},
	}
}

func (lbc *LoadBalancerClient) setCache(lb *loadbalancer.LoadBalancer, etag string) {
	lbc.Mu.Lock()
	lbc.Cache[*lb.Id] = &LbCacheObj{lb, time.Now(), etag}
	lbc.Mu.Unlock()
}

func (lbc *LoadBalancerClient) getFromCache(lbID string) *LbCacheObj {
	lbc.Mu.Lock()
	defer lbc.Mu.Unlock()
	return lbc.Cache[lbID]
}

func (lbc *LoadBalancerClient) removeFromCache(lbID string) *LbCacheObj {
	lbc.Mu.Lock()
	defer lbc.Mu.Unlock()
	return lbc.Cache[lbID]
}

func (lbc *LoadBalancerClient) getLoadBalancerBustCache(ctx context.Context, lbID string) (*loadbalancer.LoadBalancer, string, error) {
	resp, err := lbc.LbClient.GetLoadBalancer(ctx, loadbalancer.GetLoadBalancerRequest{
		LoadBalancerId: common.String(lbID),
	})
	if err != nil {
		return nil, "", err
	}

	lbc.setCache(&resp.LoadBalancer, *resp.ETag)
	return &resp.LoadBalancer, *resp.ETag, nil
}

func (lbc *LoadBalancerClient) GetBackendSetHealth(ctx context.Context, lbID string, backendSetName string) (*loadbalancer.BackendSetHealth, error) {
	resp, err := lbc.LbClient.GetBackendSetHealth(ctx, loadbalancer.GetBackendSetHealthRequest{
		LoadBalancerId: common.String(lbID),
		BackendSetName: common.String(backendSetName),
	})
	if err != nil {
		return nil, err
	}

	return &resp.BackendSetHealth, nil
}

func (lbc *LoadBalancerClient) UpdateNetworkSecurityGroups(ctx context.Context, lbId string, nsgIds []string) (loadbalancer.UpdateNetworkSecurityGroupsResponse, error) {
	_, etag, err := lbc.GetLoadBalancer(ctx, lbId)
	if err != nil {
		return loadbalancer.UpdateNetworkSecurityGroupsResponse{}, err
	}

	req := loadbalancer.UpdateNetworkSecurityGroupsRequest{
		LoadBalancerId: common.String(lbId),
		IfMatch:        common.String(etag),
		UpdateNetworkSecurityGroupsDetails: loadbalancer.UpdateNetworkSecurityGroupsDetails{
			NetworkSecurityGroupIds: nsgIds,
		},
	}

	klog.Infof("Update LB NSG IDs request: %s", util.PrettyPrint(req))

	resp, err := lbc.LbClient.UpdateNetworkSecurityGroups(ctx, req)
	if util.IsServiceError(err, 412) {
		return resp, exception.NewTransientError(fmt.Errorf("unable to update NSG for LB %s due to EtagMismatch", *req.LoadBalancerId))
	}

	if err != nil {
		return resp, err
	}

	lbID, err := lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	if err != nil {
		return resp, err
	}

	_, _, err = lbc.getLoadBalancerBustCache(ctx, lbID)
	return resp, err
}

func (lbc *LoadBalancerClient) UpdateLoadBalancerShape(ctx context.Context, req loadbalancer.UpdateLoadBalancerShapeRequest) (response loadbalancer.UpdateLoadBalancerShapeResponse, err error) {
	resp, err := lbc.LbClient.UpdateLoadBalancerShape(ctx, req)
	if util.IsServiceError(err, 412) {
		return resp, exception.NewTransientError(fmt.Errorf("unable to update shape for LB %s due to EtagMismatch", *req.LoadBalancerId))
	}
	if err != nil {
		return resp, err
	}

	lbID, err := lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	if err != nil {
		return resp, err
	}

	_, _, err = lbc.getLoadBalancerBustCache(ctx, lbID)
	return resp, err
}

func (lbc *LoadBalancerClient) UpdateLoadBalancer(ctx context.Context, lbId string, displayName string, definedTags map[string]map[string]interface{},
	freeformTags map[string]string, securityAttributes map[string]map[string]interface{}) (*loadbalancer.LoadBalancer, error) {
	lb, etag, err := lbc.GetLoadBalancer(ctx, lbId)
	if err != nil {
		return nil, err
	}
	if securityAttributes == nil && lb.SecurityAttributes != nil {
		securityAttributes = map[string]map[string]interface{}{}
	}

	req := loadbalancer.UpdateLoadBalancerRequest{
		LoadBalancerId: common.String(lbId),
		IfMatch:        common.String(etag),
		UpdateLoadBalancerDetails: loadbalancer.UpdateLoadBalancerDetails{
			DisplayName:        common.String(displayName),
			DefinedTags:        definedTags,
			FreeformTags:       freeformTags,
			SecurityAttributes: securityAttributes,
		},
	}

	klog.Infof("Update lb details request: %s", util.PrettyPrint(req))
	resp, err := lbc.LbClient.UpdateLoadBalancer(ctx, req)
	if util.IsServiceError(err, 412) {
		return nil, exception.NewTransientError(fmt.Errorf("unable to update LB %s due to EtagMismatch", *req.LoadBalancerId))
	}

	if err != nil {
		return nil, err
	}

	lbID, err := lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	if err != nil {
		return nil, err
	}

	lb, _, err = lbc.getLoadBalancerBustCache(ctx, lbID)
	return lb, err
}

func (lbc *LoadBalancerClient) CreateLoadBalancer(ctx context.Context, req loadbalancer.CreateLoadBalancerRequest) (*loadbalancer.LoadBalancer, error) {
	resp, err := lbc.LbClient.CreateLoadBalancer(ctx, req)
	if err != nil {
		return nil, err
	}

	lbID, err := lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	if err != nil {
		return nil, err
	}

	lb, _, err := lbc.getLoadBalancerBustCache(ctx, lbID)
	return lb, err
}

func (lbc *LoadBalancerClient) GetLoadBalancer(ctx context.Context, lbID string) (*loadbalancer.LoadBalancer, string, error) {
	lbCache := lbc.getFromCache(lbID)

	if lbCache != nil {
		// Get new load balancer state if cache value is older than LBCacheMaxAgeInMinutes, else use from cache
		now := time.Now()
		if now.Sub(lbCache.Age).Minutes() < util.LBCacheMaxAgeInMinutes {
			return lbCache.LB, lbCache.ETag, nil
		}
		klog.Infof("Refreshing LB cache for lb %s ", lbID)
	}

	return lbc.getLoadBalancerBustCache(ctx, lbID)
}

// RefreshLoadBalancer bypasses the local cache and stores the fresh load balancer response.
func (lbc *LoadBalancerClient) RefreshLoadBalancer(ctx context.Context, lbID string) (*loadbalancer.LoadBalancer, string, error) {
	return lbc.getLoadBalancerBustCache(ctx, lbID)
}

func (lbc *LoadBalancerClient) DeleteLoadBalancer(ctx context.Context, lbID string) error {

	deleteLoadBalancerRequest := loadbalancer.DeleteLoadBalancerRequest{
		LoadBalancerId: common.String(lbID),
	}

	klog.Infof("Deleting load balancer with request %s", util.PrettyPrint(deleteLoadBalancerRequest))
	resp, err := lbc.LbClient.DeleteLoadBalancer(ctx, deleteLoadBalancerRequest)
	svcErr, ok := common.IsServiceError(err)
	if ok && (svcErr.GetHTTPStatusCode() == 409 || svcErr.GetHTTPStatusCode() == 404) {
		lbc.removeFromCache(lbID)
		// already deleting or deleted so nothing to do.
		klog.Infof("Delete load balancer operation returned code %d for load balancer %s, it may be already deleted.", svcErr.GetHTTPStatusCode(), lbID)
		return nil
	}
	if err != nil {
		return err
	}

	lbc.removeFromCache(lbID)

	klog.Infof("Delete load balancer response: lb id: %s, work request id: %s, opc request id: %s.", lbID, *resp.OpcWorkRequestId, *resp.OpcRequestId)

	return err
}

func (lbc *LoadBalancerClient) createRoutingPolicy(
	ctx context.Context,
	lbID string,
	policyName string,
	rules []loadbalancer.RoutingRule) error {

	lb, _, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	_, ok := lb.RoutingPolicies[policyName]
	if ok {
		// already created so nothing to do.
		klog.Infof("Routing policy %s already present in load balancer %s. Skipping creation..", policyName, lbID)
		return nil
	}

	lb, _, err = lbc.validateRoutingBackendsWithRefresh(ctx, lbID, policyName, lb, "", rules)
	if err != nil {
		return err
	}

	createPolicyRequest := loadbalancer.CreateRoutingPolicyRequest{
		LoadBalancerId: lb.Id,
		CreateRoutingPolicyDetails: loadbalancer.CreateRoutingPolicyDetails{
			Name:                     common.String(policyName),
			ConditionLanguageVersion: loadbalancer.CreateRoutingPolicyDetailsConditionLanguageVersionV1,
			Rules:                    rules,
		},
	}

	klog.Infof("Creating routing policy with request: %s", util.PrettyPrint(createPolicyRequest))
	resp, err := lbc.LbClient.CreateRoutingPolicy(ctx, createPolicyRequest)

	if util.IsServiceError(err, 409) {
		klog.Infof("Create routing policy operation returned code %d for load balancer %s. Routing policy %s may be already present.", 409, lbID, policyName)
		return nil
	}

	// This depends on error message specifics, no better way to handle it right now
	if util.IsServiceError(err, 400) && strings.Contains(err.Error(), "contains a rule referencing BackendSet") &&
		strings.Contains(err.Error(), "which does not exist in load balancer") {
		// Can't create this RoutingPolicy for now since a related backendSet isn't created
		klog.Errorf("Create routing policy operation returned code %d for load balancer %s due to a missing backendset for policy %s",
			400, lbID, policyName)
		return exception.NewTransientError(err)
	}

	if err != nil {
		return err
	}

	klog.Infof("Create routing policy response: name: %s, work request id: %s, opc request id: %s.", policyName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) DeleteRoutingPolicy(
	ctx context.Context,
	lbID string,
	policyName string) error {

	deleteRoutingPolicyRequest := loadbalancer.DeleteRoutingPolicyRequest{
		LoadBalancerId:    &lbID,
		RoutingPolicyName: &policyName,
	}

	klog.Infof("Delete routing policy with request %s ", util.PrettyPrint(deleteRoutingPolicyRequest))
	resp, err := lbc.LbClient.DeleteRoutingPolicy(ctx, deleteRoutingPolicyRequest)

	if util.IsServiceError(err, 404) {
		klog.Infof("Delete routing policy operation returned code %d for load balancer %s. Routing policy %s may be already deleted.", 404, lbID, policyName)
		return nil
	}

	if err != nil {
		return err
	}

	klog.Infof("Delete routing policy response: name: %s, work request id: %s, opc request id: %s.", policyName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) DeleteBackendSet(ctx context.Context, lbID string, backendSetName string) error {

	lb, _, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	_, ok := lb.BackendSets[backendSetName]
	if !ok {
		// nothing to delete since it already doesn't exist.
		klog.Infof("Backend set %s not found in load balancer %s. Skipping deletion..", backendSetName, lbID)
		return nil
	}

	backendSetDeleteRequest := loadbalancer.DeleteBackendSetRequest{
		LoadBalancerId: lb.Id,
		BackendSetName: common.String(backendSetName),
	}

	klog.Infof("Deleting backend set with request %s", util.PrettyPrint(backendSetDeleteRequest))
	resp, err := lbc.LbClient.DeleteBackendSet(ctx, backendSetDeleteRequest)
	if util.IsServiceError(err, 404) {
		// it was already deleted so nothing to do.
		klog.Infof("Delete backend set operation returned code %d for load balancer %s. Backend set %s may be already deleted.", 404, lbID, backendSetName)
		return nil
	}

	// This depends on error message specifics, no better way to handle it right now
	if util.IsServiceError(err, 400) && strings.Contains(err.Error(), "Can't remove backend set") &&
		strings.Contains(err.Error(), "since it is used in routing policy") {
		// Can't delete this BackendSet for now since a related routing policy isn't deleted
		klog.Errorf("Delete backend set operation returned code %d for load balancer %s due to a routing policy referencing BackendSet %s",
			400, lbID, backendSetName)
		return exception.NewTransientError(err)
	}

	if err != nil {
		return err
	}

	klog.Infof("Delete backend set response: name: %s, work request id: %s, opc request id: %s.", backendSetName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) DeleteListener(ctx context.Context, lbID string, listenerName string) error {

	lb, _, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	_, ok := lb.Listeners[listenerName]
	if !ok {
		// nothing to delete since it already doesn't exist.
		klog.Infof("Listener %s not found in load balancer %s. Skipping deletion..", listenerName, lbID)
		return nil
	}

	deleteListenerRequest := loadbalancer.DeleteListenerRequest{
		LoadBalancerId: lb.Id,
		ListenerName:   common.String(listenerName),
	}

	klog.Infof("Deleting listener with request %s", util.PrettyPrint(deleteListenerRequest))
	resp, err := lbc.LbClient.DeleteListener(ctx, deleteListenerRequest)
	if util.IsServiceError(err, 404) {
		// it was already deleted so nothing to do.
		klog.Infof("Delete listener operation returned code %d for load balancer %s. Listener %s may be already deleted.", 404, lbID, listenerName)
		return nil
	}

	if err != nil {
		return err
	}

	klog.Infof("Delete listener response: name: %s, work request id: %s, opc request id: %s.", listenerName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) CreateBackendSet(
	ctx context.Context,
	lbID string,
	backendSetName string,
	policy string,
	healthChecker *loadbalancer.HealthCheckerDetails,
	sslConfig *loadbalancer.SslConfigurationDetails,
	appCookie *loadbalancer.SessionPersistenceConfigurationDetails,
	lbCookie *loadbalancer.LbCookieSessionPersistenceConfigurationDetails,
	backends ...[]loadbalancer.BackendDetails) error {
	unlock := lbc.mutationLocks.lock(lbID)
	defer unlock()

	// Refresh inside the per-LB lock so concurrent workers cannot all act on
	// the same cached state and submit duplicate create operations.
	lb, _, err := lbc.getLoadBalancerBustCache(ctx, lbID)
	if err != nil {
		return err
	}

	_, ok := lb.BackendSets[backendSetName]
	if ok {
		klog.Infof("Backend set %s already present in load balancer %s. Skipping creation..", backendSetName, lbID)
		return nil
	}

	createBackendSetRequest := loadbalancer.CreateBackendSetRequest{
		LoadBalancerId: lb.Id,
		CreateBackendSetDetails: loadbalancer.CreateBackendSetDetails{
			Name:                                    common.String(backendSetName),
			Policy:                                  common.String(policy),
			HealthChecker:                           healthChecker,
			SslConfiguration:                        sslConfig,
			SessionPersistenceConfiguration:         appCookie,
			LbCookieSessionPersistenceConfiguration: lbCookie,
		},
	}
	if len(backends) > 0 {
		createBackendSetRequest.CreateBackendSetDetails.Backends = backends[0]
	}

	klog.Infof("Creating backend set with request: %s", util.PrettyPrint(createBackendSetRequest))
	resp, err := lbc.LbClient.CreateBackendSet(ctx, createBackendSetRequest)

	if util.IsServiceError(err, 409) {
		klog.Infof("Create backend set operation returned code %d for load balancer %s. Backend set %s may be already present.", 409, lbID, backendSetName)
		_, _, _ = lbc.getLoadBalancerBustCache(ctx, lbID)
		return nil
	}

	if err != nil {
		return err
	}

	klog.Infof("Create backend set response: name: %s, work request id: %s, opc request id: %s.", backendSetName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) EnsureRoutingPolicy(
	ctx context.Context,
	lbID string,
	listenerName string,
	rules []loadbalancer.RoutingRule) error {

	lb, _, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	found := false
	for name := range lb.RoutingPolicies {
		if name == listenerName {
			found = true
			break
		}
	}

	if !found {
		err = lbc.createRoutingPolicy(ctx, lbID, listenerName, rules)
		if err != nil {
			return err
		}
	}

	err = lbc.setRoutingPolicyOnListener(ctx, lbID, listenerName)
	if err != nil {
		return err
	}

	return lbc.updateRoutingPolicyRules(ctx, lbID, listenerName, rules)
}

func (lbc *LoadBalancerClient) updateRoutingPolicyRules(ctx context.Context, lbID string, policyName string, rules []loadbalancer.RoutingRule) error {
	lb, etag, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	var actualRoutingRules []loadbalancer.RoutingRule
	for name, routingPolicy := range lb.RoutingPolicies {
		if name == policyName {
			actualRoutingRules = routingPolicy.Rules
			break
		}
	}

	needsUpdate := false
	if len(actualRoutingRules) == len(rules) {
		for i, lbRule := range actualRoutingRules {
			if !reflect.DeepEqual(lbRule, rules[i]) {
				klog.Infof("Rules %s and %s are different.", *lbRule.Name, *rules[i].Name)
				klog.Infof("Conditions %s and %s.", *lbRule.Condition, *rules[i].Condition)
				needsUpdate = true
				break
			}
		}
	} else {
		klog.Infof("Found difference between expected and existing rule count. This requires an update.")
		needsUpdate = true
	}

	if !needsUpdate {
		klog.Infof("No difference in routing rules. No routing policy update required.")
		return nil
	}

	lb, etag, err = lbc.validateRoutingBackendsWithRefresh(ctx, lbID, policyName, lb, etag, rules)
	if err != nil {
		return err
	}

	klog.Infof("Routing policy %s for lb %s needs update.", policyName, lbID)

	updateRoutingPolicyRequest := loadbalancer.UpdateRoutingPolicyRequest{
		IfMatch:           common.String(etag),
		LoadBalancerId:    lb.Id,
		RoutingPolicyName: common.String(policyName),
		UpdateRoutingPolicyDetails: loadbalancer.UpdateRoutingPolicyDetails{
			Rules: rules,
		},
	}

	klog.Infof("Updating routing policy with request: %s", util.PrettyPrint(updateRoutingPolicyRequest))
	resp, err := lbc.LbClient.UpdateRoutingPolicy(ctx, updateRoutingPolicyRequest)
	if util.IsServiceError(err, 412) {
		return exception.NewTransientError(fmt.Errorf("unable to update routing policy %s for LB %s due to EtagMismatch", policyName, *lb.Id))
	}

	// This depends on error message specifics, no better way to handle it right now
	if util.IsServiceError(err, 400) && strings.Contains(err.Error(), "contains a rule referencing BackendSet") &&
		strings.Contains(err.Error(), "which does not exist in load balancer") {
		// Can't update this RoutingPolicy for now since a related backendSet isn't created
		klog.Errorf("UpdateRoutingPolicy operation returned code %d for load balancer %s due to a missing backendset for policy %s",
			400, lbID, policyName)
		return exception.NewTransientError(err)
	}

	if err != nil {
		return err
	}

	klog.Infof("Update routing policy response: name: %s, work request id: %s, opc request id: %s.", policyName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) validateRoutingBackendsWithRefresh(
	ctx context.Context,
	lbID string,
	policyName string,
	lb *loadbalancer.LoadBalancer,
	etag string,
	rules []loadbalancer.RoutingRule) (*loadbalancer.LoadBalancer, string, error) {
	if err := validateRoutingRuleBackendSets(lb, policyName, rules); err == nil {
		return lb, etag, nil
	}

	freshLB, freshETag, err := lbc.RefreshLoadBalancer(ctx, lbID)
	if err != nil {
		return nil, "", err
	}
	return freshLB, freshETag, validateRoutingRuleBackendSets(freshLB, policyName, rules)
}

func validateRoutingRuleBackendSets(lb *loadbalancer.LoadBalancer, policyName string, rules []loadbalancer.RoutingRule) error {
	for _, rule := range rules {
		for _, action := range rule.Actions {
			forwardAction, ok := action.(loadbalancer.ForwardToBackendSet)
			if !ok {
				continue
			}

			if forwardAction.BackendSetName == nil {
				continue
			}

			backendSetName := *forwardAction.BackendSetName
			if _, ok := lb.BackendSets[backendSetName]; !ok {
				return exception.NewTransientError(fmt.Errorf("routing policy %s references backendset %s which does not exist in load balancer %s", policyName, backendSetName, *lb.Id))
			}
		}
	}
	return nil
}

// UpdateBackends updates Backends for backendSetName, while preserving sslConfig, policy, and healthChecker details
func (lbc *LoadBalancerClient) UpdateBackends(ctx context.Context, lbID string, backendSetName string, backends []loadbalancer.BackendDetails) error {
	unlock := lbc.mutationLocks.lock(lbID)
	defer unlock()
	for _, backend := range backends {
		if backend.IpAddress == nil || *backend.IpAddress == "" || backend.Port == nil || *backend.Port <= 0 {
			return fmt.Errorf("invalid desired backend for set %s", backendSetName)
		}
	}

	lb, _, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	backendSet, ok := lb.BackendSets[backendSetName]
	if !ok {
		return exception.NewTransientError(fmt.Errorf("backendset %s was not found", backendSetName))
	}

	actual := sets.NewString()
	for _, backend := range backendSet.Backends {
		actual.Insert(fmt.Sprintf("%s:%d", *backend.IpAddress, *backend.Port))
	}

	desired := sets.NewString()
	for _, backend := range backends {
		desired.Insert(fmt.Sprintf("%s:%d", *backend.IpAddress, *backend.Port))
	}

	if desired.Equal(actual) {
		klog.V(4).InfoS("no backend update required", "lbName", *lb.DisplayName, "lbID", *lb.Id)
		return nil
	}
	// OCI enforces a limit across the whole load balancer. Remove obsolete
	// registrations before adding replacements, keeping the last backend until
	// a replacement succeeds when the sets have no overlap.
	for _, backend := range backendSet.Backends {
		backendName := fmt.Sprintf("%s:%d", *backend.IpAddress, *backend.Port)
		if desired.Has(backendName) {
			continue
		}
		lb, etag, err := lbc.RefreshLoadBalancer(ctx, lbID)
		if err != nil {
			return err
		}
		currentSet, ok := lb.BackendSets[backendSetName]
		if !ok {
			return exception.NewTransientError(fmt.Errorf("backendset %s was not found", backendSetName))
		}
		found := false
		for _, current := range currentSet.Backends {
			if *current.IpAddress == *backend.IpAddress && *current.Port == *backend.Port {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		if len(currentSet.Backends) == 1 && len(backends) > 0 {
			break
		}
		klog.InfoS("Removing obsolete load balancer backend", "lbID", lbID, "backendSet", backendSetName, "backend", backendName)
		resp, err := lbc.LbClient.DeleteBackend(ctx, loadbalancer.DeleteBackendRequest{
			LoadBalancerId: common.String(lbID),
			BackendSetName: common.String(backendSetName),
			BackendName:    common.String(backendName),
			IfMatch:        common.String(etag),
		})
		if util.IsServiceError(err, 409) || util.IsServiceError(err, 412) {
			return exception.NewTransientError(fmt.Errorf("delete backend %s/%s: %w", backendSetName, backendName, err))
		}
		if err != nil {
			return fmt.Errorf("delete backend %s/%s: %w", backendSetName, backendName, err)
		}
		if resp.OpcWorkRequestId == nil {
			return fmt.Errorf("delete backend %s/%s returned no work request ID", backendSetName, backendName)
		}
		if _, err := lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId); err != nil {
			return fmt.Errorf("delete backend %s/%s: %w", backendSetName, backendName, err)
		}
	}

	lb, etag, err := lbc.RefreshLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}
	backendSet, ok = lb.BackendSets[backendSetName]
	if !ok {
		return exception.NewTransientError(fmt.Errorf("backendset %s was not found", backendSetName))
	}
	actual = sets.NewString()
	for _, backend := range backendSet.Backends {
		actual.Insert(fmt.Sprintf("%s:%d", *backend.IpAddress, *backend.Port))
	}
	if desired.Equal(actual) {
		return nil
	}

	sslConfig, err := backendSetSslConfigurationDetailsFromCurrent(backendSet.SslConfiguration)
	if err != nil {
		return err
	}

	healthCheckerDetails := &loadbalancer.HealthCheckerDetails{
		Protocol:          backendSet.HealthChecker.Protocol,
		UrlPath:           backendSet.HealthChecker.UrlPath,
		Port:              backendSet.HealthChecker.Port,
		ReturnCode:        backendSet.HealthChecker.ReturnCode,
		Retries:           backendSet.HealthChecker.Retries,
		TimeoutInMillis:   backendSet.HealthChecker.TimeoutInMillis,
		IntervalInMillis:  backendSet.HealthChecker.IntervalInMillis,
		ResponseBodyRegex: backendSet.HealthChecker.ResponseBodyRegex,
		IsForcePlainText:  backendSet.HealthChecker.IsForcePlainText,
	}

	policy := *backendSet.Policy

	return lbc.UpdateBackendSet(ctx, lbID, etag, *backendSet.Name, policy, healthCheckerDetails, sslConfig, backends,
		backendSet.SessionPersistenceConfiguration, backendSet.LbCookieSessionPersistenceConfiguration)
}

// UpdateBackendSetDetails updates sslConfig, policy, healthChecker, and session persistence configs while preserving existing backends
func (lbc *LoadBalancerClient) UpdateBackendSetDetails(ctx context.Context, lbID string, etag string,
	backendSet *loadbalancer.BackendSet, sslConfig *loadbalancer.SslConfigurationDetails,
	healthCheckerDetails *loadbalancer.HealthCheckerDetails, policy string,
	appCookie *loadbalancer.SessionPersistenceConfigurationDetails,
	lbCookie *loadbalancer.LbCookieSessionPersistenceConfigurationDetails) error {
	if sslConfig != nil {
		var err error
		sslConfig, err = backendSetSslConfigurationDetailsWithPreservedPolicy(sslConfig, backendSet.SslConfiguration)
		if err != nil {
			return err
		}
	}

	backends := make([]loadbalancer.BackendDetails, len(backendSet.Backends))
	for i := range backendSet.Backends {
		backend := backendSet.Backends[i]
		backends[i] = loadbalancer.BackendDetails{
			IpAddress: backend.IpAddress,
			Port:      backend.Port,
			Weight:    backend.Weight,
			Drain:     backend.Drain,
			Backup:    backend.Backup,
			Offline:   backend.Offline,
		}
	}

	return lbc.UpdateBackendSet(ctx, lbID, etag, *backendSet.Name, policy, healthCheckerDetails, sslConfig, backends, appCookie, lbCookie)
}

func (lbc *LoadBalancerClient) UpdateBackendSet(ctx context.Context, lbID string, etag string, backendSetName string,
	policy string, healthCheckerDetails *loadbalancer.HealthCheckerDetails, sslConfig *loadbalancer.SslConfigurationDetails,
	backends []loadbalancer.BackendDetails,
	appCookie *loadbalancer.SessionPersistenceConfigurationDetails,
	lbCookie *loadbalancer.LbCookieSessionPersistenceConfigurationDetails) error {
	updateBackendSetRequest := loadbalancer.UpdateBackendSetRequest{
		IfMatch:        common.String(etag),
		LoadBalancerId: common.String(lbID),
		BackendSetName: common.String(backendSetName),
		UpdateBackendSetDetails: loadbalancer.UpdateBackendSetDetails{
			Policy:                                  common.String(policy),
			HealthChecker:                           healthCheckerDetails,
			SslConfiguration:                        sslConfig,
			Backends:                                backends,
			SessionPersistenceConfiguration:         appCookie,
			LbCookieSessionPersistenceConfiguration: lbCookie,
		},
	}

	klog.Infof("Updating backend set with request: %s", util.PrettyPrint(updateBackendSetRequest))
	resp, err := lbc.LbClient.UpdateBackendSet(ctx, updateBackendSetRequest)

	isTransient, errMsg := util.AsServiceError(err, 409, 412)
	if isTransient {
		klog.Errorf("Unable to update BackendSet %s for load balancer %s due to %s", backendSetName, lbID, errMsg)
		_, _, _ = lbc.getLoadBalancerBustCache(ctx, lbID)
		return exception.NewTransientError(err)
	}

	if err != nil {
		return err
	}

	klog.Infof("Update backend set response: name: %s, work request id: %s, opc request id: %s.",
		*updateBackendSetRequest.BackendSetName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return err
}

func (lbc *LoadBalancerClient) setRoutingPolicyOnListener(
	ctx context.Context,
	lbID string,
	routingPolicyName string) error {

	lb, etag, err := lbc.GetLoadBalancer(ctx, lbID)
	if err != nil {
		return err
	}

	var l loadbalancer.Listener
	for _, listener := range lb.Listeners {
		if *listener.Name == routingPolicyName {
			if listener.RoutingPolicyName == nil {
				l = listener
				break
			}
			if *listener.RoutingPolicyName == routingPolicyName {
				// nothing to do since it already is set on the listener
				return nil
			}

			l = listener
			break
		}
	}

	if l.Name == nil {
		return exception.NewTransientError(fmt.Errorf("listener %s not found", routingPolicyName))
	}

	return lbc.UpdateListener(ctx, lb.Id, etag, l, &routingPolicyName, nil, l.Protocol, nil)
}

func listenerSslConfigurationDetailsFromCurrent(current *loadbalancer.SslConfiguration) (*loadbalancer.SslConfigurationDetails, error) {
	if current == nil {
		return nil, nil
	}
	if err := tlspolicy.EnsureRequestableCipherSuite("listener", current.CipherSuiteName); err != nil {
		return nil, err
	}
	return &loadbalancer.SslConfigurationDetails{
		CertificateIds:  current.CertificateIds,
		CipherSuiteName: current.CipherSuiteName,
		Protocols:       current.Protocols,
	}, nil
}

func backendSetSslConfigurationDetailsFromCurrent(current *loadbalancer.SslConfiguration) (*loadbalancer.SslConfigurationDetails, error) {
	if current == nil {
		return nil, nil
	}
	if err := tlspolicy.EnsureRequestableCipherSuite("backend set", current.CipherSuiteName); err != nil {
		return nil, err
	}
	return &loadbalancer.SslConfigurationDetails{
		TrustedCertificateAuthorityIds: current.TrustedCertificateAuthorityIds,
		CipherSuiteName:                current.CipherSuiteName,
		Protocols:                      current.Protocols,
	}, nil
}

func backendSetSslConfigurationDetailsWithPreservedPolicy(desired *loadbalancer.SslConfigurationDetails,
	current *loadbalancer.SslConfiguration) (*loadbalancer.SslConfigurationDetails, error) {
	if desired == nil || current == nil {
		return desired, nil
	}
	if desired.CipherSuiteName == nil && current.CipherSuiteName != nil {
		if err := tlspolicy.EnsureRequestableCipherSuite("backend set", current.CipherSuiteName); err != nil {
			return nil, err
		}
		desired.CipherSuiteName = current.CipherSuiteName
	}
	if len(desired.Protocols) == 0 {
		desired.Protocols = current.Protocols
	}
	return desired, nil
}

func connectionConfigurationFromCurrent(current *loadbalancer.ConnectionConfiguration) *loadbalancer.ConnectionConfiguration {
	if current == nil {
		return nil
	}

	configuration := *current
	if current.IdleTimeout != nil {
		idleTimeout := *current.IdleTimeout
		configuration.IdleTimeout = &idleTimeout
	}
	if current.BackendTcpProxyProtocolVersion != nil {
		proxyProtocolVersion := *current.BackendTcpProxyProtocolVersion
		configuration.BackendTcpProxyProtocolVersion = &proxyProtocolVersion
	}
	configuration.BackendTcpProxyProtocolOptions = append([]loadbalancer.ConnectionConfigurationBackendTcpProxyProtocolOptionsEnum(nil), current.BackendTcpProxyProtocolOptions...)
	return &configuration
}

func (lbc *LoadBalancerClient) UpdateListener(ctx context.Context, lbId *string, etag string, l loadbalancer.Listener, routingPolicyName *string,
	sslConfigurationDetails *loadbalancer.SslConfigurationDetails, protocol *string, defaultBackendSet *string) error {
	return lbc.updateListener(ctx, lbId, etag, l, routingPolicyName, sslConfigurationDetails, nil, protocol, defaultBackendSet, true)
}

// UpdateListenerWithConnectionConfiguration updates a listener while explicitly
// managing its connection configuration.
func (lbc *LoadBalancerClient) UpdateListenerWithConnectionConfiguration(ctx context.Context, lbId *string, etag string, l loadbalancer.Listener, routingPolicyName *string,
	sslConfigurationDetails *loadbalancer.SslConfigurationDetails, connectionConfiguration *loadbalancer.ConnectionConfiguration, protocol *string, defaultBackendSet *string) error {
	return lbc.updateListener(ctx, lbId, etag, l, routingPolicyName, sslConfigurationDetails, connectionConfiguration, protocol, defaultBackendSet, true)
}

func (lbc *LoadBalancerClient) ClearListenerSSL(ctx context.Context, lbId *string, etag string, l loadbalancer.Listener, routingPolicyName *string,
	protocol *string, defaultBackendSet *string) error {
	effectiveProtocol := protocol
	if effectiveProtocol == nil || *effectiveProtocol == "" {
		effectiveProtocol = l.Protocol
	}
	if effectiveProtocol != nil && util.IsListenerProtocolTLSRequired(*effectiveProtocol) {
		listenerName := "unknown"
		if l.Name != nil {
			listenerName = *l.Name
		}
		return fmt.Errorf("TLSPolicyUnsupported: cannot clear TLS from %s listener %s", *effectiveProtocol, listenerName)
	}
	return lbc.updateListener(ctx, lbId, etag, l, routingPolicyName, nil, nil, protocol, defaultBackendSet, false)
}

// ClearListenerSSLWithConnectionConfiguration clears listener TLS while retaining
// an explicitly managed connection configuration.
func (lbc *LoadBalancerClient) ClearListenerSSLWithConnectionConfiguration(ctx context.Context, lbId *string, etag string, l loadbalancer.Listener, routingPolicyName *string,
	connectionConfiguration *loadbalancer.ConnectionConfiguration, protocol *string, defaultBackendSet *string) error {
	effectiveProtocol := protocol
	if effectiveProtocol == nil || *effectiveProtocol == "" {
		effectiveProtocol = l.Protocol
	}
	if effectiveProtocol != nil && util.IsListenerProtocolTLSRequired(*effectiveProtocol) {
		listenerName := "unknown"
		if l.Name != nil {
			listenerName = *l.Name
		}
		return fmt.Errorf("TLSPolicyUnsupported: cannot clear TLS from %s listener %s", *effectiveProtocol, listenerName)
	}
	return lbc.updateListener(ctx, lbId, etag, l, routingPolicyName, nil, connectionConfiguration, protocol, defaultBackendSet, false)
}

func (lbc *LoadBalancerClient) updateListener(ctx context.Context, lbId *string, etag string, l loadbalancer.Listener, routingPolicyName *string,
	sslConfigurationDetails *loadbalancer.SslConfigurationDetails, connectionConfiguration *loadbalancer.ConnectionConfiguration, protocol *string, defaultBackendSet *string, preserveExistingSSL bool) error {

	if preserveExistingSSL && sslConfigurationDetails == nil && l.SslConfiguration != nil {
		var err error
		sslConfigurationDetails, err = listenerSslConfigurationDetailsFromCurrent(l.SslConfiguration)
		if err != nil {
			return err
		}
	}
	if connectionConfiguration == nil {
		connectionConfiguration = connectionConfigurationFromCurrent(l.ConnectionConfiguration)
	}

	if protocol == nil || *protocol == "" {
		protocol = l.Protocol
	}

	if defaultBackendSet == nil || *defaultBackendSet == "" {
		defaultBackendSet = l.DefaultBackendSetName
	}

	updateListenerRequest := loadbalancer.UpdateListenerRequest{
		IfMatch:        common.String(etag),
		LoadBalancerId: lbId,
		ListenerName:   l.Name,
		UpdateListenerDetails: loadbalancer.UpdateListenerDetails{
			Port:                    l.Port,
			Protocol:                protocol,
			DefaultBackendSetName:   defaultBackendSet,
			SslConfiguration:        sslConfigurationDetails,
			ConnectionConfiguration: connectionConfiguration,
			RoutingPolicyName:       routingPolicyName,
		},
	}

	klog.Infof("Updating listener with request: %s", util.PrettyPrint(updateListenerRequest))
	resp, err := lbc.LbClient.UpdateListener(ctx, updateListenerRequest)

	isTransient, errMsg := util.AsServiceError(err, 404, 409, 412)
	if isTransient {
		klog.Errorf("Unable to update Listener %s on load balancer %s due to %s", *l.Name, *lbId, errMsg)
		return exception.NewTransientError(err)
	}

	if err != nil {
		return wrapMultiCertificateCapabilityError(err, "UpdateListener", l.Name, sslConfigurationDetails)
	}

	// Safe logging without nil deref
	lname := ""
	if l.Name != nil {
		lname = *l.Name
	}
	wrID := ""
	if resp.OpcWorkRequestId != nil {
		wrID = *resp.OpcWorkRequestId
	}
	opcID := ""
	if resp.OpcRequestId != nil {
		opcID = *resp.OpcRequestId
	}
	klog.Infof("Update listener response: name: %s, work request id: %s, opc request id: %s.", lname, wrID, opcID)
	if resp.OpcWorkRequestId != nil {
		_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
		return wrapMultiCertificateCapabilityError(err, "UpdateListener", l.Name, sslConfigurationDetails)
	}
	// If mock or backend didn't return a work request id, treat as completed.
	return nil
}

func (lbc *LoadBalancerClient) CreateListener(ctx context.Context, lbID string, listenerPort int, listenerProtocol string,
	defaultBackendSet string, sslConfig *loadbalancer.SslConfigurationDetails) error {
	return lbc.CreateListenerWithConnectionConfiguration(ctx, lbID, listenerPort, listenerProtocol, defaultBackendSet, sslConfig, nil)
}

// CreateListenerWithConnectionConfiguration creates a listener with an optional
// explicit connection configuration.
func (lbc *LoadBalancerClient) CreateListenerWithConnectionConfiguration(ctx context.Context, lbID string, listenerPort int, listenerProtocol string,
	defaultBackendSet string, sslConfig *loadbalancer.SslConfigurationDetails, connectionConfiguration *loadbalancer.ConnectionConfiguration) error {
	unlock := lbc.mutationLocks.lock(lbID)
	defer unlock()

	// Backend sets and listeners share this lock because both mutate the same
	// load balancer configuration and OCI applies them asynchronously.
	lb, _, err := lbc.getLoadBalancerBustCache(ctx, lbID)
	if err != nil {
		return err
	}

	listenerName := util.GenerateListenerName(int32(listenerPort))

	_, ok := lb.Listeners[listenerName]
	if ok {
		klog.Infof("Listener %s already present in load balancer %s. Skipping creation..", listenerName, lbID)
		return nil
	}

	if util.IsListenerProtocolTLSRequired(listenerProtocol) {
		if sslConfig == nil {
			return fmt.Errorf("no TLS configuration provided for a %s listener at port %d", listenerProtocol, listenerPort)
		}
	}

	createListenerRequest := loadbalancer.CreateListenerRequest{
		LoadBalancerId: lb.Id,
		CreateListenerDetails: loadbalancer.CreateListenerDetails{
			DefaultBackendSetName:   common.String(defaultBackendSet),
			Port:                    common.Int(listenerPort),
			Protocol:                common.String(listenerProtocol),
			Name:                    common.String(listenerName),
			SslConfiguration:        sslConfig,
			ConnectionConfiguration: connectionConfiguration,
		},
	}

	klog.Infof("Creating listener with request %s", util.PrettyPrint(createListenerRequest))
	resp, err := lbc.LbClient.CreateListener(ctx, createListenerRequest)

	if isListenerAlreadyExistsError(err) {
		klog.Infof("Create listener operation returned code %d for load balancer %s. Listener %s may be already present.", 409, lbID, listenerName)
		if _, _, refreshErr := lbc.getLoadBalancerBustCache(ctx, lbID); refreshErr != nil {
			return exception.NewTransientError(fmt.Errorf("listener %s may already be present in load balancer %s, and refresh failed: %w", listenerName, lbID, refreshErr))
		}
		return exception.NewTransientError(fmt.Errorf("listener %s may already be present in load balancer %s: %w", listenerName, lbID, err))
	}

	if err != nil {
		return wrapMultiCertificateCapabilityError(err, "CreateListener", common.String(listenerName), sslConfig)
	}

	klog.Infof("Create listener response: name: %s, work request id: %s, opc request id: %s.", listenerName, *resp.OpcWorkRequestId, *resp.OpcRequestId)
	_, err = lbc.waitForWorkRequest(ctx, *resp.OpcWorkRequestId)
	return wrapMultiCertificateCapabilityError(err, "CreateListener", common.String(listenerName), sslConfig)
}

func isListenerAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	if util.IsServiceError(err, 409) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already has listener") || strings.Contains(message, "listener already exists")
}

func wrapMultiCertificateCapabilityError(err error, operation string, listenerName *string, sslConfigurationDetails *loadbalancer.SslConfigurationDetails) error {
	if err == nil || sslConfigurationDetails == nil || len(sslConfigurationDetails.CertificateIds) <= 1 {
		return err
	}

	svcErr, hasServiceError := common.IsServiceError(err)
	isCandidateCapabilityError := strings.Contains(err.Error(), "work request failed")
	if hasServiceError {
		statusCode := svcErr.GetHTTPStatusCode()
		isCandidateCapabilityError = isCandidateCapabilityError || statusCode == 400 || statusCode == 403 || statusCode == 422
	}

	if !isCandidateCapabilityError {
		return err
	}

	resolvedListenerName := "unknown"
	if listenerName != nil && *listenerName != "" {
		resolvedListenerName = *listenerName
	}

	klog.Warningf("%s failed for listener %s with %d certificates; OCI LB multi-cert capability may be unavailable: %v",
		operation, resolvedListenerName, len(sslConfigurationDetails.CertificateIds), err)
	return &multiCertificateCapabilityError{cause: err}
}

func (lbc *LoadBalancerClient) waitForWorkRequest(ctx context.Context, workRequestID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	for {
		resp, err := lbc.LbClient.GetWorkRequest(ctx, loadbalancer.GetWorkRequestRequest{
			WorkRequestId: common.String(workRequestID),
		})
		if err != nil {
			return "", err
		}

		if resp.LifecycleState == loadbalancer.WorkRequestLifecycleStateSucceeded {
			if _, _, err := lbc.getLoadBalancerBustCache(ctx, *resp.LoadBalancerId); err != nil {
				klog.Warningf("Unable to refresh load balancer cache after work request %s succeeded: %v", workRequestID, err)
			}
			return *resp.LoadBalancerId, nil
		}

		if resp.LifecycleState == loadbalancer.WorkRequestLifecycleStateFailed {
			err := fmt.Errorf("work request failed: %+v", resp.ErrorDetails)

			// This is hacky, we don't want to publish an event here since the resources will eventually show up / request won't be tried
			if len(resp.ErrorDetails) > 0 && resp.ErrorDetails[0].ErrorCode == loadbalancer.WorkRequestErrorErrorCodeBadInput &&
				resp.ErrorDetails[0].Message != nil &&
				(strings.Contains(*resp.ErrorDetails[0].Message, "has no listener") || strings.Contains(*resp.ErrorDetails[0].Message, "has no backend set")) {
				return "", exception.NewTransientError(err)
			}

			return "", err
		}

		time.Sleep(10 * time.Second)
	}
}
