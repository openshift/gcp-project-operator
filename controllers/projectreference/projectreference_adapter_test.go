package projectreference_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	condition "github.com/openshift/gcp-project-operator/pkg/condition"
	"github.com/openshift/gcp-project-operator/pkg/configmap"
	"github.com/openshift/gcp-project-operator/pkg/util"
	"github.com/openshift/gcp-project-operator/pkg/util/mocks"
	"go.uber.org/mock/gomock"
	"google.golang.org/api/cloudresourcemanager/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iam/v1"
	"k8s.io/apimachinery/pkg/types"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	. "github.com/openshift/gcp-project-operator/controllers/projectreference"

	gcpv1alpha1 "github.com/openshift/gcp-project-operator/api/v1alpha1"
	mockconditions "github.com/openshift/gcp-project-operator/pkg/util/mocks/condition"
	mockGCP "github.com/openshift/gcp-project-operator/pkg/util/mocks/gcpclient"
	testStructs "github.com/openshift/gcp-project-operator/pkg/util/mocks/structs"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var (
	errMock              = errors.New("mockError")
	stopProcessingResult = util.OperationResult{
		RequeueDelay:   0,
		RequeueRequest: false,
		CancelRequest:  true,
	}

	continueProcessingResult = util.OperationResult{
		RequeueDelay:   0,
		RequeueRequest: false,
		CancelRequest:  false,
	}
)

var _ = Describe("ProjectreferenceAdapter", func() {
	var (
		adapter          *ReferenceAdapter
		projectReference *gcpv1alpha1.ProjectReference
		mockKubeClient   *mocks.MockClient
		mockGCPClient    *mockGCP.MockClient
		mockConditions   *mockconditions.MockConditions
		mockStatusWriter *mocks.MockStatusWriter
		projectClaim     *gcpv1alpha1.ProjectClaim
		err              error
		mockCtrl         *gomock.Controller
		configMap        configmap.OperatorConfigMap
	)

	BeforeEach(func() {
		projectReference = testStructs.NewProjectReferenceBuilder().GetProjectReference()
		projectClaim = testStructs.NewProjectClaimBuilder().GetProjectClaim()
		mockCtrl = gomock.NewController(GinkgoT())
		mockStatusWriter = mocks.NewMockStatusWriter(mockCtrl)
		mockKubeClient = mocks.NewMockClient(mockCtrl)
		mockGCPClient = mockGCP.NewMockClient(mockCtrl)
		mockConditions = mockconditions.NewMockConditions(mockCtrl)
		configMap = configmap.OperatorConfigMap{
			BillingAccount: "fake-account",
			ParentFolderID: "fake-folderID",
		}
	})
	AfterEach(func() {
		mockCtrl.Finish()
	})
	JustBeforeEach(func() {
		claimLink := types.NamespacedName{Name: projectReference.Spec.ProjectClaimCRLink.Name, Namespace: projectReference.Spec.ProjectClaimCRLink.Namespace}
		mockKubeClient.EXPECT().Get(gomock.Any(), claimLink, gomock.Any()).SetArg(2, *projectClaim)
		adapter, err = NewReferenceAdapter(context.TODO(), projectReference, logf.Log.WithName("Test Logger"), mockKubeClient, mockGCPClient, mockConditions, configMap)
		Expect(err).NotTo(HaveOccurred())
	})
	Context("generated project names", func() {
		It("are shorter than 30 characters", func() {
			projectID, err := GenerateProjectID()
			Expect(err).NotTo(HaveOccurred())
			Expect(len(projectID)).To(BeNumerically("<=", 30))
		})

		It("are longer than 6 characters", func() {
			projectID, err := GenerateProjectID()
			Expect(err).NotTo(HaveOccurred())
			Expect(len(projectID)).To(BeNumerically(">=", 6))
		})

		It("start with a lowercase letter", func() {
			projectID, err := GenerateProjectID()
			Expect(err).NotTo(HaveOccurred())
			Expect("abcdefghijklmnopqrstuvwxyz").To(ContainSubstring(string(projectID[0])))
		})

		It("contains only lowercase letters, numbers or hyphens", func() {
			projectID, err := GenerateProjectID()
			Expect(err).NotTo(HaveOccurred())
			for _, char := range projectID {
				Expect("abcdefghijklmnopqrstuvwxyz1234567890-").To(ContainSubstring(string(char)))
			}
		})
	})

	Context("EnsureProjectClaimUpdated", func() {
		Context("When ProjectReference is in creating state", func() {
			BeforeEach(func() {
				projectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusCreating
			})

			It("returns without altering ProjectClaim", func() {
				oldClaim := projectClaim.DeepCopy()
				_, err := EnsureProjectClaimReady(adapter)
				Expect(err).NotTo(HaveOccurred())
				Expect(adapter.ProjectClaim).To(Equal(oldClaim))
			})
		})
		Context("When ProjectReference is in Ready state", func() {
			BeforeEach(func() {
				projectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusReady
			})

			Context("When ProjectClaim is in Ready state", func() {
				BeforeEach(func() {
					projectClaim.Status.State = gcpv1alpha1.ClaimStatusReady
				})

				It("returns without altering ProjectClaim", func() {
					oldClaim := projectClaim.DeepCopy()
					_, err := EnsureProjectClaimReady(adapter)
					Expect(err).NotTo(HaveOccurred())
					Expect(adapter.ProjectClaim).To(Equal(oldClaim))
				})
			})

			Context("When ProjectClaim is in Error with an active escalation record", func() {
				BeforeEach(func() {
					projectClaim.Status.State = gcpv1alpha1.ClaimStatusError
					projectClaim.Status.Conditions = []gcpv1alpha1.Condition{{
						Type:   gcpv1alpha1.ConditionProjectReferenceEscalation,
						Status: corev1.ConditionTrue,
					}}
				})

				It("does not overwrite the terminal Error state with Ready", func() {
					conditions := &adapter.ProjectClaim.Status.Conditions
					mockConditions.EXPECT().HasCondition(conditions, gcpv1alpha1.ConditionProjectReferenceEscalation).Return(true)
					mockConditions.EXPECT().FindCondition(conditions, gcpv1alpha1.ConditionProjectReferenceEscalation).Return(&adapter.ProjectClaim.Status.Conditions[0], true)

					res, err := EnsureProjectClaimReady(adapter)
					Expect(err).NotTo(HaveOccurred(),
						"leaving an escalated claim untouched should not fail")
					Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
						"an escalated ClaimStatusError is terminal and must not silently flip back to Ready once the ProjectReference is healthy")
					Expect(res).To(Equal(util.ContinueOperationResult()),
						"the reconcile must continue to the pending-claim check instead of updating the claim")
				})
			})

			Context("When ProjectClaim is not in Ready state", func() {
				Context("When compute API is ready", func() {
					BeforeEach(func() {
						projectClaim.Status.State = gcpv1alpha1.ClaimStatusPending
						projectClaim.Spec.GCPProjectID = ""
						projectReference.Spec.GCPProjectID = "fake-gcp-project"

					})

					Context("When availability zones are not set", func() {
						BeforeEach(func() {
							mockGCPClient.EXPECT().ListAvailabilityZones(gomock.Any(), gomock.Any()).Return([]string{"zone1", "zone2", "zone3"}, nil)
							mockKubeClient.EXPECT().Update(gomock.Any(), gomock.Any()).Times(1)
							mockConditions.EXPECT().SetCondition(gomock.Any(), gcpv1alpha1.ConditionComputeApiReady, corev1.ConditionTrue, "QueryAvailabilityZonesSucceeded", "ComputeAPI ready, successfully queried availability zones").Times(1)
						})
						It("updates the ProjectClaim with availability zones", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).NotTo(HaveOccurred())
							Expect(adapter.ProjectClaim.Spec.AvailabilityZones).To(Equal([]string{"zone1", "zone2", "zone3"}))
						})

					})

					Context("When availability zones are set but GCPProjectID are not", func() {
						BeforeEach(func() {
							mockGCPClient.EXPECT().ListAvailabilityZones(gomock.Any(), gomock.Any()).Return([]string{"zone1", "zone2", "zone3"}, nil)
							mockKubeClient.EXPECT().Update(gomock.Any(), gomock.Any())
							mockConditions.EXPECT().SetCondition(gomock.Any(), gcpv1alpha1.ConditionComputeApiReady, corev1.ConditionTrue, "QueryAvailabilityZonesSucceeded", "ComputeAPI ready, successfully queried availability zones").Times(1)
						})
						It("updates the ProjectClaim with availability zones", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).NotTo(HaveOccurred())
							Expect(adapter.ProjectClaim.Spec.AvailabilityZones).To(Equal([]string{"zone1", "zone2", "zone3"}))
						})

					})
					Context("When availability zones are set already", func() {
						BeforeEach(func() {
							projectClaim.Spec.AvailabilityZones = []string{"zone1", "zone2", "zone3"}
							projectClaim.Spec.GCPProjectID = "fake-id"
							mockKubeClient.EXPECT().Status().Return(mockStatusWriter).Times(1)
							mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Times(1)
						})

						It("sets state to Ready", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).NotTo(HaveOccurred())
							Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusReady))

						})
					})
				})
				Context("When compute API is not ready", func() {
					var (
						fakeCondition  gcpv1alpha1.Condition
						conditionFound bool
					)
					JustBeforeEach(func() {
						mockConditions.EXPECT().FindCondition(gomock.Any(), gcpv1alpha1.ConditionComputeApiReady).Return(&fakeCondition, conditionFound).Times(1)
					})
					BeforeEach(func() {
						projectClaim.Status.State = gcpv1alpha1.ClaimStatusPending
						projectClaim.Spec.GCPProjectID = ""
						projectReference.Spec.GCPProjectID = "fake-gcp-project"

						conditionFound = false
						mockConditions.EXPECT().SetCondition(gomock.Any(), gcpv1alpha1.ConditionComputeApiReady, corev1.ConditionFalse, "QueryAvailabilityZonesFailed", "ComputeAPI not yet ready, couldn't query availability zones").Times(1)
						mockGCPClient.EXPECT().ListAvailabilityZones(gomock.Any(), gomock.Any()).Return([]string{}, errors.New("googleapi: Error 403: Access Not Configured. Compute Engine API has not been used in project"))
						mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
						mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
					})

					Context("When compute API is not ready and no condition is set, yet", func() {
						It("does not return an error", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).NotTo(HaveOccurred())
							Expect(adapter.ProjectClaim.Status.State).NotTo(Equal(gcpv1alpha1.ClaimStatusReady))
						})
					})
					Context("When compute API is not ready after 8 minutes", func() {
						BeforeEach(func() {
							conditionFound = true
							fakeCondition = gcpv1alpha1.Condition{
								Type:               gcpv1alpha1.ConditionComputeApiReady,
								Status:             corev1.ConditionFalse,
								LastProbeTime:      metav1.NewTime(time.Now()),
								LastTransitionTime: metav1.NewTime(time.Now().Add(-9 * time.Minute)),
								Reason:             "fake-reason",
								Message:            "fake-message",
							}
						})
						It("does not return an error", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).NotTo(HaveOccurred())
							Expect(adapter.ProjectClaim.Status.State).NotTo(Equal(gcpv1alpha1.ClaimStatusReady))
						})
					})
					Context("When compute API is not ready after 11 minutes", func() {
						BeforeEach(func() {
							conditionFound = true
							fakeCondition = gcpv1alpha1.Condition{
								Type:               gcpv1alpha1.ConditionComputeApiReady,
								Status:             corev1.ConditionFalse,
								LastProbeTime:      metav1.NewTime(time.Now()),
								LastTransitionTime: metav1.NewTime(time.Now().Add(-11 * time.Minute)),
								Reason:             "fake-reason",
								Message:            "fake-message",
							}

						})
						It("returns an error", func() {
							_, err := EnsureProjectClaimReady(adapter)
							Expect(err).To(HaveOccurred())
							Expect(adapter.ProjectClaim.Status.State).NotTo(Equal(gcpv1alpha1.ClaimStatusReady))
						})
					})
				})
			})

			Context("SetProjectReferenceCondition()", func() {
				var (
					err           = errors.New("fake reconcile error")
					reason        = "ReconcileError"
					conditionType = gcpv1alpha1.ConditionError
				)
				Context("when no conditions defined before and the err is nil", func() {
					It("It returns nil ", func() {
						errTemp := adapter.SetProjectReferenceCondition(reason, nil)
						Expect(errTemp).To(BeNil())
					})
				})
				Context("when the err comes from reconcileHandler", func() {
					It("It should update the CRD", func() {
						conditions := &adapter.ProjectReference.Status.Conditions
						mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
						mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
						mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, err.Error()).Times(1)
						_ = adapter.SetProjectReferenceCondition(reason, err)
					})
				})
				Context("when the err has been resolved", func() {
					It("It should update the CRD condition status as resolved", func() {
						conditions := &adapter.ProjectReference.Status.Conditions
						*conditions = append(*conditions, gcpv1alpha1.Condition{})
						mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
						mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
						mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionFalse, "ReconcileErrorResolved", "").Times(1)
						_ = adapter.SetProjectReferenceCondition(reason, nil)
					})
				})
			})
		})
	})

	Context("EnsureProjectCreated", func() {

		Context("When CCS project", func() {
			JustBeforeEach(func() {
				projectReference.Spec.CCS = true
			})

			It("it continues processing", func() {
				result, err := EnsureProjectCreated(adapter)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(continueProcessingResult))
			})
		})

		Context("When non-CCS project", func() {
			Context("When it fails to create Project", func() {

				Context("When it fails to get project", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return(nil, errMock)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
					})
				})

				Context("When the lifecycleStatus is LIFECYCLE_STATE_UNSPECIFIED", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "foo", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
					})
				})

				Context("When the lifecycleStatus is DELETE_REQUESTED and fails to update projectReference status", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "DELETE_REQUESTED", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
						mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(errMock)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
					})
				})

				Context("When the project is inactive and update projectReference status successfully", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "DELETE_REQUESTED", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
						mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
						result, err := EnsureProjectCreated(adapter)
						Expect(err).ToNot(HaveOccurred())
						Expect(result).To(Equal(stopProcessingResult))
					})
				})

				Context("When the project doesn't exist and fails to create one", func() {

					Context("When fails to clear projectID", func() {
						It("It requeues with error", func() {
							mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "ACTIVE", ProjectId: "foo"}}, nil)
							mockGCPClient.EXPECT().CreateProject(gomock.Any(), gomock.Any()).Return(nil, errMock)
							mockKubeClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(errMock)
							_, err := EnsureProjectCreated(adapter)
							Expect(err).To(HaveOccurred())
							Expect(strings.Contains(err.Error(), "could not clear project ID")).To(BeTrue())
						})
					})

					Context("When it clears projectID successfully", func() {
						It("It requeues with error", func() {
							mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "ACTIVE", ProjectId: "foo"}}, nil)
							mockGCPClient.EXPECT().CreateProject(gomock.Any(), gomock.Any()).Return(nil, errMock)
							mockKubeClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
							_, err := EnsureProjectCreated(adapter)
							Expect(err).To(HaveOccurred())
							Expect(strings.Contains(err.Error(), "could not clear project ID")).To(BeFalse())
							Expect(strings.Contains(err.Error(), "could not create project. Parent Folder ID")).To(BeTrue())
						})
					})
				})
			})

			Context("When it fails to configure Billing API", func() {
				Context("When it fails to list APIs", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "ACTIVE", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(nil, errMock)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
					})
				})

				Context("When it fails to enable Billing API", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "ACTIVE", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return([]string{"foo"}, nil)
						mockGCPClient.EXPECT().EnableAPI(gomock.Any(), gomock.Any()).Return(errMock)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
						Expect(strings.Contains(err.Error(), "Error enabling cloudbilling.googleapis.com api for project")).To(BeTrue())
					})
				})

				Context("When it fails to create Cloud Billing account", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: "ACTIVE", ProjectId: projectReference.Spec.GCPProjectID}}, nil)
						mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return([]string{"cloudbilling.googleapis.com"}, nil)
						mockGCPClient.EXPECT().CreateCloudBillingAccount(gomock.Any(), gomock.Any()).Return(errMock)
						_, err := EnsureProjectCreated(adapter)
						Expect(err).To(HaveOccurred())
						Expect(strings.Contains(err.Error(), "error creating CloudBilling")).To(BeTrue())
					})
				})

			})
		})

	})

	Context("EnsureProjectConfigured", func() {
		JustBeforeEach(func() {
			projectReference.Spec.GCPProjectID = "Some fake id"
			projectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusCreating
		})

		Context("When it fails to configure APIS", func() {
			Context("When it fails to list APIs", func() {
				It("It requeues with error", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return([]string{}, errMock)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).To(HaveOccurred())
				})
			})

			Context("When it fails to enable APIs", func() {
				It("It requeues with error", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return([]string{}, nil)
					mockGCPClient.EXPECT().EnableAPI(gomock.Any(), gomock.Any()).Return(errMock)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).To(HaveOccurred())
				})
			})
		})

		Context("When it fails to configure Service Accounts", func() {
			Context("When it fails to get Service Accounts", func() {
				Context("When it fails to create Service Account", func() {
					Context("When it fails to create Service Account with fakeError", func() {
						It("It requeues with error", func() {
							mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
							mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(nil, errMock)
							mockGCPClient.EXPECT().CreateServiceAccount(gomock.Any(), gomock.Any()).Return(nil, errMock)
							_, err := EnsureProjectConfigured(adapter)
							Expect(err).To(HaveOccurred())
						})
					})

					Context("When it fails to create Service Account with matchesAlreadyExistsError", func() {
						It("It requeues with delay", func() {
							mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
							mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(nil, errMock)
							mockGCPClient.EXPECT().CreateServiceAccount(gomock.Any(), gomock.Any()).Return(nil, errors.New("googleapi: Error 409:foo"))
							result, err := EnsureProjectConfigured(adapter)
							Expect(err).ToNot(HaveOccurred())
							Expect(result).To(Equal(util.OperationResult{
								RequeueDelay:   30 * time.Second,
								RequeueRequest: true,
								CancelRequest:  false,
							}))
						})
					})
				})
			})

			Context("When it fails to configure IAM policy", func() {
				Context("When it fails to get IAM Policy", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
						mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(nil, errMock)
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).To(HaveOccurred())
					})
				})

				Context("When it fails to set IAM Policy", func() {
					It("It requeues with error", func() {
						mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
						mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, errMock)
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).To(HaveOccurred())
					})
				})
			})
		})

		Context("When it fails to create credentials", func() {
			Context("When it fails to get Service Account", func() {
				It("It requeues with error", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(nil, errMock)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).To(HaveOccurred())
				})
			})

			Context("When it fails to create Service Account Key", func() {
				It("It requeues with error", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().CreateServiceAccountKey(gomock.Any()).Return(nil, errMock)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).To(HaveOccurred())
				})
			})

			Context("When it fails to create secret", func() {
				It("It requeues with error", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().CreateServiceAccountKey(gomock.Any()).Return(&iam.ServiceAccountKey{PrivateKeyData: "YWRtaW4="}, nil)
					mockKubeClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(errMock)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).To(HaveOccurred())
				})
			})
		})

		Context("When it create credentials successfully", func() {
			Context("Credential Secret already exists", func() {
				It("Continue execute", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).ToNot(HaveOccurred())
				})
			})

			Context("Create a secret successfully", func() {
				It("Continue execute", func() {
					mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
					mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
					mockGCPClient.EXPECT().CreateServiceAccountKey(gomock.Any()).Return(&iam.ServiceAccountKey{PrivateKeyData: "YWRtaW4="}, nil)
					mockKubeClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).ToNot(HaveOccurred())
				})
			})
		})

		Context("When ccsConsoleAccess configured", func() {
			JustBeforeEach(func() {
				mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
				mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
				mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
				mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
				mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
				mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
				mockGCPClient.EXPECT().CreateServiceAccountKey(gomock.Any()).Return(&iam.ServiceAccountKey{PrivateKeyData: "YWRtaW4="}, nil)
				mockKubeClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)

				adapter.OperatorConfig.CCSConsoleAccess = []string{"example-group@xxx.com"}
			})

			Context("When it is a non CCS project", func() {
				It("nothing to do", func() {
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).ToNot(HaveOccurred())
				})
			})

			Context("When it is a CCS project", func() {
				JustBeforeEach(func() {
					projectReference.Spec.CCS = true
				})

				Context("When only one ccsConsoleAccessAccount are configured", func() {
					It("It doesn't need to create a service account", func() {
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).ToNot(HaveOccurred())
					})
				})

				Context("When multiple ccsConsoleAccessAccount are configured", func() {
					JustBeforeEach(func() {
						adapter.OperatorConfig.CCSConsoleAccess = []string{"foo", "bar"}
					})
					It("repeat the process", func() {
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).ToNot(HaveOccurred())
					})
				})
			})
		})

		Context("When ccsReadOnlyConsoleAccess configured", func() {
			JustBeforeEach(func() {
				mockGCPClient.EXPECT().ListAPIs(gomock.Any()).Return(OSDRequiredAPIS, nil)
				mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
				mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
				mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Return(nil, nil)
				mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errMock)
				mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: "foo"}, nil)
				mockGCPClient.EXPECT().CreateServiceAccountKey(gomock.Any()).Return(&iam.ServiceAccountKey{PrivateKeyData: "YWRtaW4="}, nil)
				mockKubeClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)

				adapter.OperatorConfig.CCSReadOnlyConsoleAccess = []string{"example-group@xxx.com"}
			})

			Context("When it is a non CCS project", func() {
				It("nothing to do", func() {
					_, err := EnsureProjectConfigured(adapter)
					Expect(err).ToNot(HaveOccurred())
				})
			})

			Context("When it is a CCS project", func() {
				JustBeforeEach(func() {
					projectReference.Spec.CCS = true
				})

				Context("When only one ccsReadOnlyConsoleAccessAccount are configured", func() {
					It("It doesn't need to create a service account", func() {
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).ToNot(HaveOccurred())
					})
				})

				Context("When multiple ccsReadOnlyConsoleAccessAccount are configured", func() {
					JustBeforeEach(func() {
						adapter.OperatorConfig.CCSReadOnlyConsoleAccess = []string{"foo", "bar"}
					})
					It("repeat the process", func() {
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
						mockGCPClient.EXPECT().SetIamPolicy(gomock.Any())
						_, err := EnsureProjectConfigured(adapter)
						Expect(err).ToNot(HaveOccurred())
					})
				})
			})
		})
	})

	Context("IsDeletionRequested", func() {
		Context("If there is a deletionTimestamp", func() {
			It("returns true", func() {
				deletionTime := metav1.NewTime(time.Date(2009, 11, 17, 20, 34, 58, 651387237, time.UTC))
				projectReference.SetDeletionTimestamp(&deletionTime)
				Expect(adapter.IsDeletionRequested()).To(BeTrue())
			})
		})
		Context("If there is no deletionTimestamp", func() {
			It("returns false", func() {
				projectReference.SetDeletionTimestamp(nil)
				Expect(adapter.IsDeletionRequested()).NotTo(BeTrue())
			})
		})
	})

	Context("EnsureFinalizerDeleted", func() {
		Context("When the finalizer exists", func() {
			It("removes the finalizer and updates the instance", func() {
				adapter.ProjectReference.SetFinalizers([]string{FinalizerName})
				mockKubeClient.EXPECT().Update(gomock.Any(), projectReference)
				err := adapter.EnsureFinalizerDeleted()
				Expect(err).ToNot(HaveOccurred())
				Expect(projectReference.Finalizers).ToNot(ContainElement(FinalizerName))
			})
		})
		Context("When the finalizer does not exist", func() {
			It("does nothing", func() {
				projectReference.SetFinalizers(util.Filter(projectReference.GetFinalizers(), FinalizerName))
				err := adapter.EnsureFinalizerDeleted()
				Expect(err).ToNot(HaveOccurred())
				Expect(projectReference.Finalizers).ToNot(ContainElement(FinalizerName))
			})
		})
	})

	Context("EnsureFinalizerAdded", func() {
		Context("When the finalizer does not exist", func() {
			It("adds the finalizer and updates the instance", func() {
				projectReference.SetFinalizers(util.Filter(projectReference.GetFinalizers(), FinalizerName))
				mockKubeClient.EXPECT().Update(gomock.Any(), projectReference)
				_, err := EnsureFinalizerAdded(adapter)
				Expect(err).ToNot(HaveOccurred())
				Expect(projectReference.Finalizers).To(ContainElement(FinalizerName))
			})
		})
		Context("When the finalizer exists", func() {
			It("does nothing", func() {
				adapter.ProjectReference.SetFinalizers([]string{FinalizerName})
				_, err := EnsureFinalizerAdded(adapter)
				Expect(err).ToNot(HaveOccurred())
				Expect(projectReference.Finalizers).To(ContainElement(FinalizerName))
			})
		})
	})

	Context("EnsureProjectCleanedUp", func() {
		var (
			projectState string
			email        string
			testPolicy   cloudresourcemanager.Policy
		)
		BeforeEach(func() {
			projectReference.Spec.GCPProjectID = "fake-id"
			projectState = "ACTIVE"
			email = "Some Email"
			mockGCPClient.EXPECT().GetServiceAccount(gomock.Any()).Return(&iam.ServiceAccount{Email: email}, nil).Times(1)
			mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&cloudresourcemanager.Policy{}, nil)
			mockGCPClient.EXPECT().DeleteServiceAccount(gomock.Eq(email)).Return(nil).Times(1)
		})
		Context("When it's a non-CCS Project", func() {
			JustBeforeEach(func() {
				mockGCPClient.EXPECT().ListProjects().Return([]*cloudresourcemanager.Project{{LifecycleState: projectState, ProjectId: projectReference.Spec.GCPProjectID}}, nil)
			})
			Context("When the lifecycleStatus is unknown", func() {
				BeforeEach(func() {
					projectState = "UNKNOWN"
				})
				It("returns an error", func() {
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).To(HaveOccurred())
				})
			})
			Context("When the lifecycleStatus is LIFECYCLE_STATE_UNSPECIFIED", func() {
				BeforeEach(func() {
					projectState = "LIFECYCLE_STATE_UNSPECIFIED"
				})
				It("returns an error", func() {
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).To(HaveOccurred())
				})
			})
			Context("When the lifecycleStatus is DELETE_REQUESTED", func() {
				BeforeEach(func() {
					projectState = "DELETE_REQUESTED"
				})
				It("deletes the project", func() {
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).SetArg(2, corev1.Secret{}).Times(2)
					mockKubeClient.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(1)
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).NotTo(HaveOccurred())
				})
			})
			Context("When the lifecycleStatus is ACTIVE", func() {
				It("deletes the project", func() {
					mockGCPClient.EXPECT().DeleteProject(gomock.Any()).Times(1)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).SetArg(2, corev1.Secret{}).Times(2)
					mockKubeClient.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(1)
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).NotTo(HaveOccurred())
				})
			})
			Context("When it cannot delete the project", func() {
				It("returns an error", func() {
					mockGCPClient.EXPECT().DeleteProject(gomock.Any()).Times(1)
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).SetArg(2, corev1.Secret{}).Times(2)
					mockKubeClient.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(errors.New("Cannot delete the project"))
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).To(HaveOccurred())
				})
			})

		})
		Context("When it's a CCS project", func() {
			BeforeEach(func() {
				projectReference.Spec.CCS = true
			})
			It("doesn't delete the project", func() {
				mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).SetArg(2, corev1.Secret{}).Times(2)
				mockKubeClient.EXPECT().Delete(gomock.Any(), gomock.Any())
				err := adapter.EnsureProjectCleanedUp()
				Expect(err).NotTo(HaveOccurred())
			})
			Context("When SRE console access has been configured", func() {
				JustBeforeEach(func() {
					adapter.OperatorConfig.CCSConsoleAccess = []string{"SREAcc"}
					adapter.OperatorConfig.CCSReadOnlyConsoleAccess = []string{"SREViewOnly"}

					bindings := []*cloudresourcemanager.Binding{
						{Role: "role/admin", Members: []string{"group:SREAcc", "customerAcc"}},
						{Role: "role/viewer", Members: []string{"group:SREViewOnly", "customerAcc"}},
					}
					testPolicy = cloudresourcemanager.Policy{Bindings: bindings}

				})
				It("removes the Policies for that access", func() {
					mockKubeClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).SetArg(2, corev1.Secret{}).Times(2)
					mockKubeClient.EXPECT().Delete(gomock.Any(), gomock.Any())
					// delete CCSConsoleAccess and CCSReadOnlyConsoleAccess
					mockGCPClient.EXPECT().GetIamPolicy(gomock.Any()).Return(&testPolicy, nil).Times(2)
					mockGCPClient.EXPECT().SetIamPolicy(gomock.Any()).Times(2)
					err := adapter.EnsureProjectCleanedUp()
					Expect(err).NotTo(HaveOccurred())
				})
			})
		})
	})

	Context("UpdateProjectID", func() {
		BeforeEach(func() {
			mockKubeClient.EXPECT().Update(gomock.Any(), gomock.Any())
		})
		It("Sets a new projectid", func() {
			projectIDBefore := projectReference.Spec.GCPProjectID
			err := adapter.UpdateProjectID()
			Expect(err).NotTo(HaveOccurred())
			Expect(projectReference.Spec.GCPProjectID).NotTo(Equal(projectIDBefore))
		})

	})

	Context("PropagateErrorToProjectClaim()", func() {
		var (
			reconcileErr   = errors.New("googleapi: Error 400: IAM policy members limit exceeded")
			reason         = "ReconcileError"
			conditionType  = gcpv1alpha1.ConditionProjectReferenceError
			escalationType = gcpv1alpha1.ConditionProjectReferenceEscalation
		)

		Context("when there is an error and no previous error condition", func() {
			It("records the error on a dedicated ProjectReference condition without changing state", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, reconcileErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, reconcileErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a reconcile error should not itself fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"a non-terminal error with no prior condition must not change the claim state immediately")
			})
		})

		Context("when the error is a terminal GCP 400 error", func() {
			It("sets ClaimStatusError immediately without waiting for threshold", func() {
				terminalErr := &googleapi.Error{Code: 400, Message: "IAM policy members limit exceeded"}
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, terminalErr.Error()).Times(1)
				mockConditions.EXPECT().SetCondition(conditions, escalationType, corev1.ConditionTrue, reason, terminalErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, terminalErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a terminal error should not itself fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
					"a terminal GCP 400 error must escalate the claim to Error immediately")
			})
		})

		Context("when the error is a terminal GCP 403 error (not API-not-ready)", func() {
			It("sets ClaimStatusError immediately", func() {
				terminalErr := &googleapi.Error{Code: 403, Message: "The caller does not have permission"}
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, terminalErr.Error()).Times(1)
				mockConditions.EXPECT().SetCondition(conditions, escalationType, corev1.ConditionTrue, reason, terminalErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, terminalErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a terminal error should not itself fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
					"a terminal GCP 403 error must escalate the claim to Error immediately")
			})
		})

		Context("when the error is a wrapped terminal GCP error", func() {
			It("unwraps and sets ClaimStatusError immediately", func() {
				apiErr := &googleapi.Error{Code: 400, Message: "Quota exceeded"}
				wrappedErr := fmt.Errorf("could not configure project: %w", apiErr)
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, wrappedErr.Error()).Times(1)
				mockConditions.EXPECT().SetCondition(conditions, escalationType, corev1.ConditionTrue, reason, wrappedErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, wrappedErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a wrapped terminal error should not itself fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
					"a wrapped terminal GCP error must be unwrapped and escalate the claim to Error immediately")
			})
		})

		Context("when the error is a 403 Compute API not ready", func() {
			It("does not treat it as terminal", func() {
				apiNotReadyErr := &googleapi.Error{Code: 403, Message: "Access Not Configured. Compute Engine API has not been used in project 12345"}
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, apiNotReadyErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, apiNotReadyErr)
				Expect(err).NotTo(HaveOccurred(), "propagating an API-not-ready error should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"a Compute API not-ready error is transient and must not escalate the claim immediately")
			})
		})

		Context("when the error is a non-terminal GCP 409 conflict", func() {
			It("does not set ClaimStatusError immediately", func() {
				conflictErr := &googleapi.Error{Code: 409, Message: "already exists"}
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&gcpv1alpha1.Condition{Type: conditionType}, false)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, conflictErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, conflictErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a conflict error should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"a GCP 409 conflict is transient and must not escalate the claim immediately")
			})
		})

		Context("when the error has persisted beyond the threshold", func() {
			It("sets ClaimStatusError on the ProjectClaim", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				pastThreshold := metav1.NewTime(time.Now().Add(-(PersistentErrorThreshold + time.Minute)))
				existingCondition := &gcpv1alpha1.Condition{
					Type:               conditionType,
					Status:             corev1.ConditionTrue,
					Reason:             reason,
					Message:            "earlier failure",
					LastTransitionTime: pastThreshold,
				}
				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(existingCondition, true)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, reconcileErr.Error()).Times(1)
				mockConditions.EXPECT().SetCondition(conditions, escalationType, corev1.ConditionTrue, reason, reconcileErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, reconcileErr)
				Expect(err).NotTo(HaveOccurred(), "escalating a persisted error should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
					"an error persisting beyond PersistentErrorThreshold must escalate the claim to Error even though the message changed since the episode started")
			})
		})

		Context("when the error has not yet persisted beyond the threshold", func() {
			It("does not set ClaimStatusError", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject

				recent := metav1.NewTime(time.Now().Add(-(PersistentErrorThreshold - 25*time.Minute)))
				existingCondition := &gcpv1alpha1.Condition{
					Type:               conditionType,
					Status:             corev1.ConditionTrue,
					Reason:             reason,
					Message:            reconcileErr.Error(),
					LastTransitionTime: recent,
				}
				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(existingCondition, true)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, reconcileErr.Error()).Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, reconcileErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a below-threshold error should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"an error persisting less than PersistentErrorThreshold must not escalate the claim")
			})
		})

		Context("when a new error message arrives mid-episode", func() {
			It("keeps the episode start time so the persistence timer is not restarted", func() {
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject
				errorStart := metav1.NewTime(time.Now().Add(-20 * time.Minute))
				adapter.ProjectClaim.Status.Conditions = []gcpv1alpha1.Condition{{
					Type:               conditionType,
					Status:             corev1.ConditionTrue,
					Reason:             reason,
					Message:            "earlier failure",
					LastTransitionTime: errorStart,
				}}
				conditions := &adapter.ProjectClaim.Status.Conditions

				differentErr := errors.New("googleapi: Error 500: a different, later failure")
				realConditionManager := condition.ConditionManager{}

				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(&adapter.ProjectClaim.Status.Conditions[0], true)
				// Run the real SetCondition semantics: it resets LastTransitionTime
				// whenever the message changes, which is exactly the behaviour the
				// episode-start preservation must counteract.
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionTrue, reason, differentErr.Error()).DoAndReturn(
					func(cs *[]gcpv1alpha1.Condition, t gcpv1alpha1.ConditionType, s corev1.ConditionStatus, r string, m string) {
						realConditionManager.SetCondition(cs, t, s, r, m)
					})
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, differentErr)
				Expect(err).NotTo(HaveOccurred(), "propagating a changed error message should not fail")
				Expect(adapter.ProjectClaim.Status.Conditions[0].LastTransitionTime).To(Equal(errorStart),
					"a changed error message must not restart the persistence timer: LastTransitionTime must keep marking the start of the error episode")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"the episode is 20 minutes old, still below the 30 minute threshold, so the claim must not escalate yet")
			})
		})

		Context("when the ProjectClaim is already in Error state", func() {
			It("returns nil without any updates", func() {
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusError

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, reconcileErr)
				Expect(err).NotTo(HaveOccurred(),
					"a claim already in Error state is terminal and propagation must be a no-op")
			})
		})

		Context("when the error is nil, the reference is Ready and no previous condition exists", func() {
			It("returns nil without updating", func() {
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusReady

				mockConditions.EXPECT().HasCondition(gomock.Any(), conditionType).Return(false)
				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(),
					"a successful reconcile with no prior error condition must not trigger any status update")
			})
		})

		Context("when the error is nil and a previous error condition exists", func() {
			It("marks the condition as resolved", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusReady

				existingCondition := &gcpv1alpha1.Condition{
					Type:   conditionType,
					Status: corev1.ConditionTrue,
					Reason: reason,
				}
				mockConditions.EXPECT().HasCondition(conditions, conditionType).Return(true)
				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(existingCondition, true)
				mockConditions.EXPECT().SetCondition(conditions, conditionType, corev1.ConditionFalse, "ReconcileErrorResolved", "").Times(1)
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(),
					"marking a previous error condition resolved should not fail")
			})
		})

		Context("when the error is nil and a previous escalation was recorded", func() {
			It("resolves the episode but leaves the terminal escalation record in place", func() {
				// Simulate a manual reset that cleared only Status.State: the
				// claim is no longer in Error, so the episode can resolve once
				// the reference is Ready, but the escalation record must stay
				// active until it is removed by hand as well.
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusReady
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusReady
				adapter.ProjectClaim.Status.Conditions = []gcpv1alpha1.Condition{
					{Type: conditionType, Status: corev1.ConditionTrue, Reason: reason},
					{Type: escalationType, Status: corev1.ConditionTrue, Reason: reason},
				}

				// Run the real ConditionManager semantics so the conditions are
				// actually updated and can be asserted afterwards.
				realConditionManager := condition.ConditionManager{}
				mockConditions.EXPECT().HasCondition(gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.HasCondition).AnyTimes()
				mockConditions.EXPECT().FindCondition(gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.FindCondition).AnyTimes()
				mockConditions.EXPECT().SetCondition(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.SetCondition).AnyTimes()
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(),
					"resolving the episode after a successful reconcile should not fail")

				episode, episodeFound := realConditionManager.FindCondition(&adapter.ProjectClaim.Status.Conditions, conditionType)
				Expect(episodeFound).To(BeTrue(), "the error episode condition must still exist")
				Expect(episode.Status).To(Equal(corev1.ConditionFalse),
					"a fully successful reconcile must resolve the error episode")
				escalation, escalationFound := realConditionManager.FindCondition(&adapter.ProjectClaim.Status.Conditions, escalationType)
				Expect(escalationFound).To(BeTrue(), "the escalation record must still exist")
				Expect(escalation.Status).To(Equal(corev1.ConditionTrue),
					"the escalation record is terminal and must stay active until it is removed manually together with the state")
			})
		})

		Context("when the error is nil and condition is already resolved", func() {
			It("does not update again", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusReady

				existingCondition := &gcpv1alpha1.Condition{
					Type:   conditionType,
					Status: corev1.ConditionFalse,
					Reason: "ReconcileErrorResolved",
				}
				mockConditions.EXPECT().HasCondition(conditions, conditionType).Return(true)
				mockConditions.EXPECT().FindCondition(conditions, conditionType).Return(existingCondition, true)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(),
					"an already-resolved condition must not trigger a redundant status update")
			})
		})

		Context("when the error is nil but the reference has not reached Ready", func() {
			It("keeps the episode open instead of resolving it", func() {
				conditions := &adapter.ProjectClaim.Status.Conditions
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusCreating

				// Only HasCondition may be consulted: the early-stop reconcile
				// (e.g. EnsureProjectID regenerating a cleared project ID) must
				// neither resolve the condition nor update the claim.
				mockConditions.EXPECT().HasCondition(conditions, conditionType).Return(true)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(),
					"an early-stop reconcile must not fail")
			})
		})

		Context("when project creation repeatedly fails with ID regeneration in between", func() {
			It("keeps the episode open across the cycle and escalates after the threshold", func() {
				adapter.ProjectClaim.Status.State = gcpv1alpha1.ClaimStatusPendingProject
				adapter.ProjectReference.Status.State = gcpv1alpha1.ProjectReferenceStatusCreating

				creationErr := &googleapi.Error{Code: 500, Message: "backend error"}
				realConditionManager := condition.ConditionManager{}

				// Run the real ConditionManager semantics so the episode state
				// persists across the calls below, like it does across
				// reconciles. The type argument is gomock.Any() so the stub also
				// serves the escalation record written on escalation.
				mockConditions.EXPECT().HasCondition(gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.HasCondition).AnyTimes()
				mockConditions.EXPECT().FindCondition(gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.FindCondition).AnyTimes()
				mockConditions.EXPECT().SetCondition(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(realConditionManager.SetCondition).AnyTimes()

				// Cycle step 1: the creation attempt fails (non-terminal 500).
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err := adapter.PropagateErrorToProjectClaim(context.TODO(), reason, creationErr)
				Expect(err).NotTo(HaveOccurred(), "recording a creation failure should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusPendingProject),
					"a non-terminal creation failure must not immediately escalate the claim")

				// Cycle step 2: the follow-up reconcile regenerates the cleared
				// project ID and stops early — no error, but provisioning has
				// not succeeded either. The episode must stay open: this call
				// must not touch the condition (no status update expected).
				err = adapter.PropagateErrorToProjectClaim(context.TODO(), reason, nil)
				Expect(err).NotTo(HaveOccurred(), "an early-stop reconcile must not fail")

				episode, found := realConditionManager.FindCondition(&adapter.ProjectClaim.Status.Conditions, conditionType)
				Expect(found).To(BeTrue(), "the error episode must still exist")
				Expect(episode.Status).To(Equal(corev1.ConditionTrue),
					"an early-stop reconcile must keep the error episode open, otherwise every failure cycle restarts the persistence timer")

				// Simulate the cycle repeating for 31 minutes.
				episode.LastTransitionTime = metav1.NewTime(time.Now().Add(-(PersistentErrorThreshold + time.Minute)))

				// Cycle step 3: the next creation attempt fails again — the
				// 30-minute-old episode must now escalate the claim.
				mockKubeClient.EXPECT().Status().Return(mockStatusWriter)
				mockStatusWriter.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)

				err = adapter.PropagateErrorToProjectClaim(context.TODO(), reason, creationErr)
				Expect(err).NotTo(HaveOccurred(), "escalating the sustained failure should not fail")
				Expect(adapter.ProjectClaim.Status.State).To(Equal(gcpv1alpha1.ClaimStatusError),
					"a creation failure persisting beyond PersistentErrorThreshold must escalate the claim to Error even though ID-regeneration reconciles ran in between")
				escalation, escalated := realConditionManager.FindCondition(&adapter.ProjectClaim.Status.Conditions, escalationType)
				Expect(escalated).To(BeTrue(),
					"the escalation must be recorded so the claim controller can tell it apart from a recoverable error")
				Expect(escalation.Status).To(Equal(corev1.ConditionTrue),
					"the escalation record must be active while the claim is in the terminal Error state")
			})
		})
	})
})
