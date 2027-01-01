package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-openapi/runtime/middleware"
	"github.com/go-openapi/strfmt"
	"github.com/golang-jwt/jwt/v4"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/metrics"
	"github.com/openshift/assisted-service/models"
	params "github.com/openshift/assisted-service/pkg/context"
	"github.com/openshift/assisted-service/pkg/ocm"
	"github.com/openshift/assisted-service/restapi"
	"github.com/patrickmn/go-cache"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	"gorm.io/gorm"
)

/* AuthzHandler is the authorizer middleware that is being used for
 * RHSSO authentication cases and work with AMS to ensure tenancy
 * and user based access policies
 */
type AuthzHandler struct {
	cfg    *Config
	log    logrus.FieldLogger
	client *ocm.Client
	db     *gorm.DB
}

func (a *AuthzHandler) CreateAuthorizer() func(*http.Request) error {
	return a.authorizerMiddleware
}

func (a *AuthzHandler) isTenancyEnabled() bool {
	return a.cfg.EnableOrgTenancy
}

func (a *AuthzHandler) isOrgBasedFunctionalityEnabled() bool {
	return a.cfg.EnableOrgBasedFeatureGates
}

func (a *AuthzHandler) IsAdmin(ctx context.Context) bool {
	authPayload := ocm.PayloadFromContext(ctx)
	allowedRoles := []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole}
	return funk.Contains(allowedRoles, authPayload.Role)
}

func (a *AuthzHandler) isReadOnlyAdmin(ctx context.Context) bool {
	authPayload := ocm.PayloadFromContext(ctx)
	allowedRoles := []ocm.RoleType{ocm.ReadOnlyAdminRole}
	return funk.Contains(allowedRoles, authPayload.Role)
}

func handleOwnershipQueryError(err error) (bool, error) {
	if err != nil {
		//if user is not the owner of the object return false
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		//in case of a real db error, indicate it to the caller
		return false, err
	}
	return true, nil
}

func (a *AuthzHandler) OwnedBy(ctx context.Context, db *gorm.DB) *gorm.DB {
	if a.IsAdmin(ctx) {
		return db
	}
	if a.isTenancyEnabled() {
		return db.Where("org_id = ?", ocm.OrgIDFromContext(ctx))
	} else {
		return db.Where("user_name = ?", ocm.UserNameFromContext(ctx))
	}
}

func (a *AuthzHandler) OwnedByUser(ctx context.Context, db *gorm.DB, username string) *gorm.DB {
	// When tenancy-based access is supported, the following query returns records
	// for the input user alone. With a user-based access policy, the query returns
	// the user's records, provided it is the current user. Otherwise, it returns an
	// empty set since we do not support listing objects on behalf of other users in
	// that mode.
	if username == "" {
		return a.OwnedBy(ctx, db)
	}
	return a.OwnedBy(ctx, db).Where("user_name = ?", username)
}

func (a *AuthzHandler) isObjectOwnedByUser(id string, obj interface{}, payload *ocm.AuthPayload) (bool, error) {
	// An empty username must never be treated as ownership: a "user_name = ''"
	// query would match records whose owner column is empty. Mirrors the
	// empty-organization guard in isObjectOwnedByOrg.
	if payload.Username == "" {
		return false, nil
	}
	if a.db != nil {
		err := a.db.First(obj, "id = ? and user_name = ?", id, payload.Username).Error
		return handleOwnershipQueryError(err)
	}

	return true, nil
}

func (a *AuthzHandler) isObjectOwnedByOrg(id string, obj interface{}, payload *ocm.AuthPayload) (bool, error) {
	if payload.Organization == "" {
		return false, nil
	}
	if a.db != nil {
		err := a.db.First(obj, "id = ? and org_id = ?", id, payload.Organization).Error
		return handleOwnershipQueryError(err)
	}

	return true, nil
}

func (a *AuthzHandler) hasSubscriptionAccess(ctx context.Context, clusterId string, action string, payload *ocm.AuthPayload) (isAllowed bool, err error) {
	if isAllowed, err = a.isObjectOwnedByUser(clusterId, &common.Cluster{}, payload); isAllowed || err != nil {
		return isAllowed, err
	}
	return a.hasSubscriptionGrant(ctx, clusterId, action, payload)
}

// hasSubscriptionGrant resolves an AMS subscription edit grant for the cluster.
// The caller must have already ruled out strict ownership, so this does not
// repeat the ownership query (avoiding a redundant DB round-trip on the read
// path). The AMS AccessReview is memoized per request so listing many clusters
// that share a subscription (e.g. day-2 clusters) issues a single review.
func (a *AuthzHandler) hasSubscriptionGrant(ctx context.Context, clusterId string, action string, payload *ocm.AuthPayload) (bool, error) {
	if !a.isTenancyEnabled() {
		return false, nil
	}

	var cluster common.Cluster
	err := a.db.Select("ams_subscription_id", "openshift_cluster_id", "kind").
		First(&cluster, "id = ?", clusterId).Error
	if err != nil {
		return handleOwnershipQueryError(err)
	}

	// Handle day2 cluster access by finding the 'ams_subscription_id' of the day1 cluster.
	if cluster.Kind != nil && *cluster.Kind == models.ClusterKindAddHostsCluster {
		err = a.db.Select("ams_subscription_id").
			First(&cluster, "openshift_cluster_id = ? and kind = ?", cluster.OpenshiftClusterID, models.ClusterKindCluster).Error
		if err != nil {
			return handleOwnershipQueryError(err)
		}
	}

	if cluster.AmsSubscriptionID == "" {
		return false, nil
	}
	return a.hasClusterEditRole(ctx, payload, action, cluster.AmsSubscriptionID.String())
}

func (a *AuthzHandler) HasAccessTo(ctx context.Context, obj interface{}, action Action) (bool, error) {
	if a.isReadOnlyAdmin(ctx) {
		return action == ReadAction, nil
	} else if a.IsAdmin(ctx) {
		return true, nil
	}
	if cluster, ok := obj.(*common.Cluster); ok && cluster != nil {
		return a.checkClusterBasedAccess(ctx, cluster.ID.String(), action, ocm.PayloadFromContext(ctx))
	}
	if infraEnv, ok := obj.(*common.InfraEnv); ok && infraEnv != nil {
		return a.checkInfraEnvBasedAccess(ctx, infraEnv.ID.String(), action, ocm.PayloadFromContext(ctx))
	}
	if host, ok := obj.(*common.Host); ok && host != nil {
		if host.ClusterID != nil {
			return a.checkClusterBasedAccess(ctx, host.ClusterID.String(), action, ocm.PayloadFromContext(ctx))
		}
		return a.checkInfraEnvBasedAccess(ctx, host.InfraEnvID.String(), action, ocm.PayloadFromContext(ctx))
	}
	return false, errors.New("can not perform access check on this object")
}

func (a *AuthzHandler) HasOrgBasedCapability(ctx context.Context, capability string) (bool, error) {
	if !a.isOrgBasedFunctionalityEnabled() {
		return true, nil
	}

	username := ocm.UserNameFromContext(ctx)
	isAllowed, err := a.client.Authorization.CapabilityReview(context.Background(), fmt.Sprint(username), capability, ocm.OrganizationCapabilityType)
	a.log.Debugf("queried AMS API with CapabilityReview for username: %s about capability: %s, capability type: %s. Result: %t",
		fmt.Sprint(username), capability, ocm.OrganizationCapabilityType, isAllowed)

	if err != nil {
		a.log.WithError(err).Errorf("error getting user %s capability", capability)
	}

	return isAllowed, err
}

func (a *AuthzHandler) SetMetrics(metricsAPI metrics.API) {}

func (a *AuthzHandler) checkClusterBasedAccess(ctx context.Context, id string, action Action, payload *ocm.AuthPayload) (bool, error) {
	if a.db == nil {
		return true, nil
	}

	switch action {
	case UpdateAction:
		return a.hasSubscriptionAccess(ctx, id, ocm.AMSActionUpdate, payload)
	case DeleteAction:
		return a.hasSubscriptionAccess(ctx, id, a.deleteAMSAction(), payload)
	default:
		return a.hasClusterReadAccess(ctx, id, payload)
	}
}

// Preserve MGMT-10142's edit-grant deletion unless separate delete permission is enabled.
func (a *AuthzHandler) deleteAMSAction() string {
	if a.cfg.AllowDeleteWithEditGrant {
		return ocm.AMSActionUpdate
	}
	return ocm.AMSActionDelete
}

func (a *AuthzHandler) checkInfraEnvBasedAccess(ctx context.Context, id string, action Action, payload *ocm.AuthPayload) (bool, error) {
	if a.db == nil {
		return true, nil
	}

	if !a.isTenancyEnabled() {
		return a.isObjectOwnedByUser(id, &common.InfraEnv{}, payload)
	}

	//if the infraenv is bound to a cluster the access checks are performed
	//based on the bound cluster data. For an unbound infra-env we fall back
	//to ownership of the infra-env object itself.
	var infraEnv common.InfraEnv
	err := a.db.Select("cluster_id").First(&infraEnv, "id = ?", id).Error
	if err != nil {
		a.log.WithError(err).Errorf("failed to retrieve infra-env record %s", id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// not returning err as the response should be StatusNotFound
			return false, nil
		}
		return false, err
	}

	// Bound InfraEnvs follow the cluster's policy, including reads that mint image
	// tokens. The creator must not retain access after the cluster grant is revoked.
	if infraEnv.ClusterID != "" {
		return a.checkClusterBasedAccess(ctx, infraEnv.ClusterID.String(), action, payload)
	}

	// Unbound InfraEnvs require ownership, except for provisioners' organization-wide reads.
	if action == ReadAction {
		if owned, err := a.isObjectOwnedByUser(id, &common.InfraEnv{}, payload); owned || err != nil {
			return owned, err
		}
		isProvisioner, err := a.allowedToUseAssistedInstaller(payload.Username)
		if err != nil || !isProvisioner {
			return false, err
		}
		return a.isObjectOwnedByOrg(id, &common.InfraEnv{}, payload)
	}
	return a.isObjectOwnedByUser(id, &common.InfraEnv{}, payload)
}

func (a *AuthzHandler) authorizerMiddleware(request *http.Request) error {
	route := middleware.MatchedRouteFrom(request)
	switch authScheme := route.Authenticator.Schemes[0]; authScheme {
	case "imageAuth", "imageURLAuth":
		return a.imageTokenAuthorizer(request.Context())
	default:
		return a.ocmAuthorizer(request)
	}
}

func (a *AuthzHandler) imageTokenAuthorizer(ctx context.Context) error {
	payload := ctx.Value(restapi.AuthKey)
	if payload == nil {
		return common.NewApiError(http.StatusInternalServerError, fmt.Errorf("payload missing from authenticated context"))
	}

	claims, ok := payload.(jwt.MapClaims)
	if !ok {
		return common.NewApiError(http.StatusInternalServerError, fmt.Errorf("malformed claims payload"))
	}

	claimID, ok := claims["sub"].(string)
	if !ok {
		return common.NewApiError(http.StatusInternalServerError, fmt.Errorf("malformed sub claim"))
	}

	requestID := params.GetParam(ctx, params.InfraEnvId)
	if claimID == "" || requestID == "" {
		return common.NewApiError(http.StatusBadRequest, fmt.Errorf("infraEnv ID missing from claim or request"))
	}
	if claimID != requestID {
		return common.NewInfraError(http.StatusForbidden, fmt.Errorf("Token for infraEnv ID %s, is unauthorized to access infraEnv ID %s", claimID, requestID))
	}

	return nil
}

// ocmAuthorizer is used to authorize a request after the Auth function was called using the "Auth*" functions
// and the principal was stored in the context in the "AuthKey" context value.
func (a *AuthzHandler) ocmAuthorizer(request *http.Request) error {
	payload := ocm.PayloadFromContext(request.Context())
	username := payload.Username

	if ok := a.hasSufficientRole(request, payload); !ok {
		return common.NewInfraError(
			http.StatusForbidden,
			fmt.Errorf(
				"%s: Unauthorized to access route (insufficient role %s)",
				username, payload.Role))
	}

	// Cache only the global create decision. Resource grants must be reviewed on
	// every request so revocation is not delayed by this cache.
	isProvisioner, err := a.allowedToUseAssistedInstaller(username)
	if err != nil {
		return common.NewApiError(http.StatusInternalServerError, err)
	}

	clusterID := params.GetParam(request.Context(), params.ClusterId)
	infraEnvID := params.GetParam(request.Context(), params.InfraEnvId)

	// List handlers filter readable resources. InfraEnv registration checks the
	// cluster supplied in its body; other creation routes require a provisioner.
	if clusterID == "" && infraEnvID == "" {
		if a.requiresGlobalCreateRight(request) && !isProvisioner {
			return common.NewInfraError(
				http.StatusForbidden,
				fmt.Errorf(
					"%s: Unauthorized to access route (access review failed)",
					username))
		}
		return nil
	}

	if payload.Role == ocm.UserRole {
		action := toAction(request)
		isAllowed := true
		if clusterID != "" {
			isAllowed, err = a.checkClusterBasedAccess(request.Context(), clusterID, action, payload)
		} else if infraEnvID != "" {
			isAllowed, err = a.checkInfraEnvBasedAccess(request.Context(), infraEnvID, action, payload)
		}
		if err != nil {
			a.log.Errorf("Failed to verify access to object. Error %v", err)
			return common.NewApiError(http.StatusInternalServerError, err)
		}
		if !isAllowed {
			obj := a.getObjFromRequest(request)
			if obj != nil && action != ReadAction {
				// Check if user has read access (needed for returning an appropriate http status)
				// Returns status forbidden if only read is allowed on object
				canRead, readErr := a.HasAccessTo(request.Context(), obj, ReadAction)
				if readErr != nil {
					return common.NewApiError(http.StatusInternalServerError, readErr)
				}
				if canRead {
					return common.NewInfraError(http.StatusForbidden, fmt.Errorf("Unauthorized to manipulate object"))
				}
			}
			return common.NewApiError(http.StatusNotFound, fmt.Errorf("Object Not Found"))
		}
	}

	return nil
}

// Resource-independent writes require a provisioner, except InfraEnv registration,
// which checks the bound cluster's update permission in the handler.
func (a *AuthzHandler) requiresGlobalCreateRight(request *http.Request) bool {
	switch request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if route := middleware.MatchedRouteFrom(request); route != nil &&
		route.Operation != nil && route.Operation.ID == "RegisterInfraEnv" {
		return false
	}
	return true
}

// Provisioners retain organization-wide reads under tenancy. Other users need
// ownership or a subscription grant, including for credential downloads.
func (a *AuthzHandler) hasClusterReadAccess(ctx context.Context, id string, payload *ocm.AuthPayload) (bool, error) {
	if ownedByUser, err := a.isObjectOwnedByUser(id, &common.Cluster{}, payload); ownedByUser || err != nil {
		return ownedByUser, err
	}
	if !a.isTenancyEnabled() {
		return false, nil
	}
	isProvisioner, err := a.allowedToUseAssistedInstaller(payload.Username)
	if err != nil {
		return false, err
	}
	if isProvisioner {
		return a.isObjectOwnedByOrg(id, &common.Cluster{}, payload)
	}
	// Ownership was already ruled out above, so resolve the edit grant directly
	// instead of going through hasSubscriptionAccess, which would repeat the
	// ownership query.
	return a.hasSubscriptionGrant(ctx, id, ocm.AMSActionUpdate, payload)
}

func (a *AuthzHandler) getObjFromRequest(request *http.Request) interface{} {
	if clusterID := params.GetParam(request.Context(), params.ClusterId); clusterID != "" {
		id := strfmt.UUID(clusterID)
		cluster := &common.Cluster{Cluster: models.Cluster{ID: &id}}
		return cluster
	} else if infraEnvID := params.GetParam(request.Context(), params.InfraEnvId); infraEnvID != "" {
		id := strfmt.UUID(infraEnvID)
		infraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &id}}
		return infraEnv
	}
	return nil
}

func (a *AuthzHandler) allowedToUseAssistedInstaller(username string) (bool, error) {
	key := "assisted-installer-create:" + username
	if cached, ok := a.client.Cache.Get(key); ok {
		return cached.(bool), nil
	}
	allowed, err := a.client.Authorization.AccessReview(
		context.Background(), username, ocm.AMSActionCreate, "", ocm.BareMetalClusterResource)
	if err == nil {
		a.client.Cache.Set(key, allowed, cache.DefaultExpiration)
	}
	return allowed, err
}

// AllowedToUseAssistedInstaller reports whether the current user holds the global
// cluster-creation right. Route handlers use it to enforce the create check that
// the middleware no longer applies to every request (e.g. unbound infra-env
// registration). See cluster-draft-access-delegation #1.
func (a *AuthzHandler) AllowedToUseAssistedInstaller(ctx context.Context) (bool, error) {
	return a.allowedToUseAssistedInstaller(ocm.UserNameFromContext(ctx))
}

func (a *AuthzHandler) hasClusterEditRole(ctx context.Context, payload *ocm.AuthPayload, action, subscriptionID string) (bool, error) {
	// Memoize the AMS subscription review for the lifetime of the request so that
	// authorizing many resources sharing a subscription (or an update check
	// followed by a read check on the same object) issues a single AccessReview.
	// The cache is request-scoped and never persisted, so revocation still takes
	// effect on the next request.
	key := "edit-role|" + payload.Username + "|" + action + "|" + subscriptionID
	return a.memoize(ctx, key, func() (bool, error) {
		return a.client.Authorization.AccessReview(
			context.Background(), payload.Username, action, subscriptionID, ocm.Subscription)
	})
}

func (a *AuthzHandler) hasSufficientRole(
	request *http.Request,
	payload *ocm.AuthPayload) bool {

	route := middleware.MatchedRouteFrom(request)

	allScopesAreAllowedResponse := func() bool {
		a.log.Debugf(
			"%s: Authorized user: %s all roles are allowed",
			route.PathPattern, payload.Username)
		return true
	}

	if route.Authenticators == nil {
		return allScopesAreAllowedResponse()
	}

	authScheme := route.Authenticator.Schemes[0]
	for _, policy := range route.Authenticators {
		policyScopes, exist := policy.Scopes[authScheme]
		if !exist {
			continue
		}
		if len(policyScopes) == 0 {
			return allScopesAreAllowedResponse()
		}
		if funk.Contains(policyScopes, string(payload.Role)) {
			a.log.Debugf(
				"%s: Authorized user: %s for role: %s",
				route.PathPattern, payload.Username, payload.Role)
			return true
		}
	}
	a.log.Warnf(
		"Unauthorized user %s: insufficient role: %s allowed roles: %q",
		payload.Username,
		payload.Role,
		route.Authenticator.Scopes)
	return false
}
