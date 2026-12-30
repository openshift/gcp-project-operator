package projectclaim

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/openshift/gcp-project-operator/pkg/configmap"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gcpv1alpha1 "github.com/openshift/gcp-project-operator/api/v1alpha1"
	condition "github.com/openshift/gcp-project-operator/pkg/condition"
	gcputil "github.com/openshift/gcp-project-operator/pkg/util"
	operrors "github.com/openshift/gcp-project-operator/pkg/util/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type ProjectClaimAdapter struct {
	projectClaim     *gcpv1alpha1.ProjectClaim
	logger           logr.Logger
	client           client.Client
	projectReference *gcpv1alpha1.ProjectReference
	conditionManager condition.Conditions
}

type ObjectState bool

const (
	ObjectModified  ObjectState = true
	ObjectUnchanged ObjectState = false
)

const ProjectClaimFinalizer string = "finalizer.gcp.managed.openshift.io"
const CCSSecretFinalizer string = "finalizer.gcp.managed.openshift.io/ccs" //#nosec G101 -- not a secret
const RegionCheckFailed string = "RegionCheckFailed"
const FakeProjectClaim string = "managed.openshift.com/fake"

func NewProjectClaimAdapter(projectClaim *gcpv1alpha1.ProjectClaim, logger logr.Logger, client client.Client, manager condition.Conditions) *ProjectClaimAdapter {
	projectReference := newMatchingProjectReference(projectClaim)
	return &ProjectClaimAdapter{projectClaim, logger, client, projectReference, manager}
}

// newMatchingProjectReference creates a ProjectReference CR from a ProjectClaim
func newMatchingProjectReference(projectClaim *gcpv1alpha1.ProjectClaim) *gcpv1alpha1.ProjectReference {
	gcpProjectID := ""
	if projectClaim.Spec.CCS {
		gcpProjectID = projectClaim.Spec.CCSProjectID
	}

	return &gcpv1alpha1.ProjectReference{
		ObjectMeta: metav1.ObjectMeta{
			Name:      projectClaim.GetNamespace() + "-" + projectClaim.GetName(),
			Namespace: gcpv1alpha1.ProjectReferenceNamespace,
		},
		Spec: gcpv1alpha1.ProjectReferenceSpec{
			GCPProjectID: gcpProjectID,
			ProjectClaimCRLink: gcpv1alpha1.NamespacedName{
				Name:      projectClaim.GetName(),
				Namespace: projectClaim.GetNamespace(),
			},
			LegalEntity:     *projectClaim.Spec.LegalEntity.DeepCopy(),
			CCS:             projectClaim.Spec.CCS,
			CCSSecretRef:    *projectClaim.Spec.CCSSecretRef.DeepCopy(),
			SharedVPCAccess: projectClaim.Spec.SharedVPCAccess,
		},
	}
}

// ProjectReferenceExists checks whether a matching ProjectReference already exists
func (c *ProjectClaimAdapter) ProjectReferenceExists() (bool, error) {
	found := &gcpv1alpha1.ProjectReference{}
	err := c.client.Get(context.TODO(), types.NamespacedName{Name: c.projectReference.Name, Namespace: c.projectReference.Namespace}, found)
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// EnsureProjectClaimValidated rejects ProjectClaims whose secret-reference namespaces
// do not match the CR's own namespace, preventing cross-namespace secret access.
func (c *ProjectClaimAdapter) EnsureProjectClaimValidated() (gcputil.OperationResult, error) {
	if err := c.projectClaim.Validate(); err != nil {
		c.logger.Error(err, "ProjectClaim validation failed")
		c.projectClaim.Status.State = gcpv1alpha1.ClaimStatusError
		if updateErr := c.StatusUpdate(); updateErr != nil {
			return gcputil.RequeueWithError(updateErr)
		}
		return gcputil.StopProcessing()
	}
	return gcputil.ContinueProcessing()
}

// EnsureProjectClaimDeletionProcessed deletes ProjectClaim in cases a deletion was triggered
func (c *ProjectClaimAdapter) EnsureProjectClaimDeletionProcessed() (gcputil.OperationResult, error) {
	if c.IsProjectClaimDeletion() {
		crState, err := c.FinalizeProjectClaim()
		if crState == ObjectUnchanged || err != nil {
			return gcputil.RequeueAfter(5*time.Second, err)
		}
		return gcputil.StopProcessing()
	}
	return gcputil.ContinueProcessing()
}

// IsProjectClaimDeletion checks whether deletion was triggered for a ProjectClaim
func (c *ProjectClaimAdapter) IsProjectClaimDeletion() bool {
	return c.projectClaim.DeletionTimestamp != nil
}

// IsProjectReferenceDeletion checks whether deletion was triggered for a ProjectReference
func (c *ProjectClaimAdapter) IsProjectReferenceDeletion() bool {
	return c.projectReference.DeletionTimestamp != nil
}

// EnsureProjectClaimFinalizerDeleted removes finalizer of a ProjectClaim
func (c *ProjectClaimAdapter) EnsureProjectClaimFinalizerDeleted() error {
	c.logger.Info("Deleting ProjectClaim Finalizer")
	return c.deleteFinalizer(c.projectClaim, ProjectClaimFinalizer)
}

// EnsureCCSSecretFinalizerDeleted deletes the finalizer for the access credentials secret to the CCS gcp project
func (c *ProjectClaimAdapter) EnsureCCSSecretFinalizerDeleted() error {
	if c.projectClaim.Spec.CCS {
		secret, err := c.getCCSSecret()
		if err != nil {
			if errors.IsNotFound(err) {
				return nil
			}
			return err
		}
		c.logger.Info("Deleting CCS Secret Finalizer")
		err = c.deleteFinalizer(secret, CCSSecretFinalizer)
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteFinalizer deletes finalizer of a generic CR
func (c *ProjectClaimAdapter) deleteFinalizer(object client.Object, finalizer string) error {
	metadata, err := meta.Accessor(object)
	if err != nil {
		return operrors.Wrap(err, "Failed to delete finalizer "+finalizer)
	}
	finalizers := metadata.GetFinalizers()
	if gcputil.Contains(finalizers, finalizer) {
		metadata.SetFinalizers(gcputil.Filter(finalizers, finalizer))
		return c.client.Update(context.TODO(), object)
	}
	return nil
}

// FinalizeProjectClaim handles the deletion of a ProjectClaim, including deletion of ProjectReference and Secret
func (c *ProjectClaimAdapter) FinalizeProjectClaim() (ObjectState, error) {
	projectReferenceExists, err := c.ProjectReferenceExists()
	if err != nil {
		return ObjectUnchanged, err
	}

	projectReferenceDeletionRequested := c.IsProjectReferenceDeletion()
	if projectReferenceExists && !projectReferenceDeletionRequested {
		err := c.client.Delete(context.TODO(), c.projectReference)
		if err != nil {
			return ObjectUnchanged, err
		}
	}

	// Assure the finalizer is not deleted as long as ProjectReference exists
	if !projectReferenceExists {
		err := c.EnsureCCSSecretFinalizerDeleted()
		if err != nil {
			return ObjectUnchanged, err
		}

		err = c.EnsureProjectClaimFinalizerDeleted()
		if err != nil {
			return ObjectUnchanged, err
		}
		return ObjectModified, nil
	}

	return ObjectUnchanged, nil
}

// EnsureProjectClaimInitialized initializes ProjectClaim fields with empty values
func (c *ProjectClaimAdapter) EnsureProjectClaimInitialized() (gcputil.OperationResult, error) {

	if c.projectClaim.Status.Conditions == nil {
		c.projectClaim.Status.Conditions = []gcpv1alpha1.Condition{}
		err := c.client.Status().Update(context.TODO(), c.projectClaim)
		if err != nil {
			return gcputil.RequeueWithError(operrors.Wrap(err, "failed to initialize projectclaim"))
		}
		return gcputil.StopProcessing()
	}
	return gcputil.ContinueProcessing()
}

// EnsureProjectReferenceLink the initial ProjectClaim to the ProjectReference that has been created
func (c *ProjectClaimAdapter) EnsureProjectReferenceLink() (gcputil.OperationResult, error) {
	expectedLink := gcpv1alpha1.NamespacedName{
		Name:      c.projectReference.GetName(),
		Namespace: c.projectReference.GetNamespace(),
	}
	if c.projectClaim.Spec.ProjectReferenceCRLink == expectedLink {
		return gcputil.ContinueProcessing()
	}
	c.projectClaim.Spec.ProjectReferenceCRLink = expectedLink
	err := c.client.Update(context.TODO(), c.projectClaim)
	if err != nil {
		return gcputil.RequeueWithError(err)
	}
	return gcputil.StopProcessing()
}

// EnsureFinalizer adds finalizer to a ProjectClaim
func (c *ProjectClaimAdapter) EnsureFinalizer() (gcputil.OperationResult, error) {
	if !gcputil.Contains(c.projectClaim.GetFinalizers(), ProjectClaimFinalizer) {
		c.logger.Info("Adding Finalizer to the ProjectClaim")
		err := c.addFinalizer(c.projectClaim, ProjectClaimFinalizer)
		return gcputil.RequeueOnErrorOrStop(err)
	}
	return gcputil.ContinueProcessing()
}

// EnsureCCSSecretFinalizer adss finalizer to a CCSSecret
func (c *ProjectClaimAdapter) EnsureCCSSecretFinalizer() (gcputil.OperationResult, error) {
	if !c.projectClaim.Spec.CCS {
		return gcputil.ContinueProcessing()
	}

	secret, err := c.getCCSSecret()
	if err != nil {
		return gcputil.RequeueWithError(operrors.Wrap(err, "failed to set ccs secret finalizer"))
	}
	err = c.addFinalizer(secret, CCSSecretFinalizer)
	return gcputil.RequeueOnErrorOrContinue(err)
}

// addFinalizer adds finalizer to a generic CR
func (c *ProjectClaimAdapter) addFinalizer(object client.Object, finalizer string) error {
	metadata, err := meta.Accessor(object)
	if err != nil {
		return operrors.Wrap(err, "Failed to add finalizer "+finalizer)
	}
	finalizers := metadata.GetFinalizers()
	if !gcputil.Contains(finalizers, finalizer) {
		metadata.SetFinalizers(append(finalizers, finalizer))
		return c.client.Update(context.TODO(), object)
	}
	return nil
}

// getCCSSecret returns the CCS gcp project access credentials
func (c *ProjectClaimAdapter) getCCSSecret() (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	secretName := types.NamespacedName{
		Namespace: c.projectClaim.Spec.CCSSecretRef.Namespace,
		Name:      c.projectClaim.Spec.CCSSecretRef.Name,
	}
	err := c.client.Get(context.TODO(), secretName, secret)
	if err != nil {
		return nil, err
	}
	return secret, nil
}

// EnsureProjectReferenceExists triggers Reconcile requeue for the case a ProjectReference for a ProjectClaim doesn't exist yet
func (c *ProjectClaimAdapter) EnsureProjectReferenceExists() (gcputil.OperationResult, error) {
	projectReferenceExists, err := c.ProjectReferenceExists()
	if err != nil {
		return gcputil.RequeueWithError(err)
	}

	if !projectReferenceExists {
		return gcputil.RequeueOnErrorOrContinue(
			c.client.Create(context.TODO(), c.projectReference))
	}
	return gcputil.ContinueProcessing()
}

// EnsureProjectClaimStatePending sets a ProjectClaim State to Pending for the case ProjectReference CR is being set up
func (c *ProjectClaimAdapter) EnsureProjectClaimStatePending() (gcputil.OperationResult, error) {
	return c.EnsureProjectClaimState(gcpv1alpha1.ClaimStatusPending)
}

// EnsureProjectClaimStatePendingProject sets a ProjectClaim State to PendingProject for the case gcp project for the ProjectReference is being prepared
func (c *ProjectClaimAdapter) EnsureProjectClaimStatePendingProject() (gcputil.OperationResult, error) {
	return c.EnsureProjectClaimState(gcpv1alpha1.ClaimStatusPendingProject)
}

// hasEscalatedProjectReferenceError reports whether the ProjectReference
// controller escalated this claim to ClaimStatusError
// (ConditionProjectReferenceEscalation == True), as opposed to merely having
// an active error episode (ConditionProjectReferenceError, set on every
// reconcile error) or the claim being in Error for a region-validation
// failure. OCM stops watching a claim once it observes ClaimStatusError, so
// the escalated state is terminal: neither claim nor reference reconciliation
// resets it, and it is never cleared automatically. Recovery is manual —
// delete the claim, or reset Status.State and also remove the
// ConditionProjectReferenceEscalation condition. Resetting only the state
// leaves the condition active, so any later Error state (e.g. from a
// region-validation failure) stays protected as well. Errors that did not
// originate there — notably region-validation errors, including while a
// non-escalated error episode is active — remain recoverable.
func (c *ProjectClaimAdapter) hasEscalatedProjectReferenceError() bool {
	conditions := &c.projectClaim.Status.Conditions
	if !c.conditionManager.HasCondition(conditions, gcpv1alpha1.ConditionProjectReferenceEscalation) {
		return false
	}
	condition, _ := c.conditionManager.FindCondition(conditions, gcpv1alpha1.ConditionProjectReferenceEscalation)
	return condition.Status == corev1.ConditionTrue
}

// EnsureProjectClaimState sets the Status of a ProjectClaim
func (c *ProjectClaimAdapter) EnsureProjectClaimState(state gcpv1alpha1.ClaimStatus) (gcputil.OperationResult, error) {
	if c.projectClaim.Status.State == state {
		return gcputil.ContinueProcessing()
	}

	// An Error state escalated by the ProjectReference controller is terminal
	// for the claim; see hasEscalatedProjectReferenceError. Do not reset it from
	// ordinary claim reconciliation.
	if c.projectClaim.Status.State == gcpv1alpha1.ClaimStatusError && c.hasEscalatedProjectReferenceError() {
		return gcputil.ContinueProcessing()
	}

	if state == gcpv1alpha1.ClaimStatusPending && c.projectClaim.Status.State != gcpv1alpha1.ClaimStatusError {
		if c.projectClaim.Status.State != "" {
			return gcputil.ContinueProcessing()
		}
	}

	if state == gcpv1alpha1.ClaimStatusPendingProject && c.projectClaim.Status.State != gcpv1alpha1.ClaimStatusPending {
		return gcputil.ContinueProcessing()
	}

	c.projectClaim.Status.State = state
	return gcputil.RequeueOnErrorOrStop(c.StatusUpdate())
}

// SetProjectClaimCondition calls SetCondition() with project claim conditions
func (c *ProjectClaimAdapter) SetProjectClaimCondition(conditionType gcpv1alpha1.ConditionType, reason string, err error) (gcputil.OperationResult, error) {
	conditions := &c.projectClaim.Status.Conditions
	if err != nil {
		c.conditionManager.SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, err.Error())
		return gcputil.RequeueOnErrorOrStop(c.StatusUpdate())
	}

	if !c.conditionManager.HasCondition(conditions, conditionType) {
		return gcputil.ContinueProcessing()
	}
	reason = reason + "Resolved"
	if condition, _ := c.conditionManager.FindCondition(conditions, conditionType); condition.Reason == reason {
		return gcputil.ContinueProcessing()
	}

	c.conditionManager.SetCondition(conditions, conditionType, corev1.ConditionFalse, reason, "")
	return gcputil.RequeueOnErrorOrStop(c.StatusUpdate())
}

// IsRegionSupported checks if current region is supported.
// It returns an error message if a region is not supported.
func (c *ProjectClaimAdapter) IsRegionSupported() (bool, error) {
	if c.projectClaim.Spec.CCS {
		return true, nil
	}

	operatorConfigMap, err := configmap.GetOperatorConfigMap(context.TODO(), c.client)
	if err != nil {
		return true, operrors.Wrap(err, "could not find the OperatorConfigMap")
	}
	if gcputil.Contains(operatorConfigMap.DisabledRegions, c.projectClaim.Spec.Region) {
		return false, nil
	}
	return true, nil
}

// EnsureRegionSupported modifies projectClaim.Status.State with result from IsRegionSupported.
// If a region is not supported it returns an error and sets projectClaim.Status.State to ClaimStatusError.
func (c *ProjectClaimAdapter) EnsureRegionSupported() (gcputil.OperationResult, error) {
	supported, err := c.IsRegionSupported()
	if err != nil {
		return gcputil.RequeueWithError(err)
	}

	if !supported {
		c.projectClaim.Status.State = gcpv1alpha1.ClaimStatusError
		err = operrors.ErrRegionNotSupported
	}

	// Recover from a region-validation error: the region is supported again, so
	// the claim may leave Error and resume provisioning. An Error escalated by
	// the ProjectReference controller must be preserved (see
	// hasEscalatedProjectReferenceError).
	if supported && c.projectClaim.Status.State == gcpv1alpha1.ClaimStatusError && !c.hasEscalatedProjectReferenceError() {
		c.projectClaim.Status.State = gcpv1alpha1.ClaimStatusPending
	}
	return c.SetProjectClaimCondition(gcpv1alpha1.ConditionInvalid, RegionCheckFailed, err)
}

// StatusUpdate updates the project claim status
func (c *ProjectClaimAdapter) StatusUpdate() error {
	if err := c.client.Status().Update(context.TODO(), c.projectClaim); err != nil {
		return operrors.Wrap(err, fmt.Sprintf("failed to update ProjectClaim state for %s", c.projectClaim.Name))
	}

	return nil
}
