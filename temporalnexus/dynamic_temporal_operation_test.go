package temporalnexus_test

import (
	"context"
	"testing"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// TestNexusDynamicWorkflowTestEnvironment checks that named Nexus operation handler takes precedence over the dynamic handler.
func TestNexusDynamicWorkflowTestEnvironment(t *testing.T) {
	for _, tc := range []struct{ operation, want string }{
		{"named", "static"},
		{"echo", "echo:input"},
		{"another", "another:input"},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			service := nexus.NewService("tools")

			// Register a dynamic operation that simply returns the <operation_name>:<input>.
			require.NoError(t, service.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
				temporalnexus.DynamicTemporalOperationOptions{
					Start: func(ctx context.Context, _ temporalnexus.NexusClient, input converter.RawValue, opts temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
						require.NotEmpty(t, opts.RequestID)
						var value string
						if err := converter.GetDefaultDataConverter().FromPayload(input.Payload(), &value); err != nil {
							return temporalnexus.TemporalOperationResult[any]{}, err
						}
						return temporalnexus.NewSyncResult[any](nexus.ExtractHandlerInfo(ctx).Operation + ":" + value), nil
					},
				},
			)))
			service.MustRegister(nexus.NewSyncOperation("named", func(context.Context, string, nexus.StartOperationOptions) (string, error) {
				return "static", nil
			}))
			caller := func(ctx workflow.Context) (string, error) {
				var value string
				err := workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, tc.operation, "input", workflow.NexusOperationOptions{}).Get(ctx, &value)
				return value, err
			}
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			// The callback receives a RawValue after the payload codec has decoded it.
			env.SetDataConverter(converter.NewCodecDataConverter(
				converter.GetDefaultDataConverter(), converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true}),
			))
			env.RegisterNexusService(service)
			started := false
			env.SetOnNexusOperationStartedListener(func(service, operation string, input converter.EncodedValue) {
				require.Equal(t, "tools", service)
				require.Equal(t, tc.operation, operation)
				var value string
				require.NoError(t, input.Get(&value))
				require.Equal(t, "input", value)
				started = true
			})
			env.ExecuteWorkflow(caller)
			require.True(t, started)
			require.NoError(t, env.GetWorkflowError())
			var result string
			require.NoError(t, env.GetWorkflowResult(&result))
			require.Equal(t, tc.want, result)
			if tc.operation != "named" {
				require.NotNil(t, service.Operation(tc.operation))
			}
		})
	}
}

// TestNexusDynamicWorkflowTestEnvironmentMock checks that a Nexus operation handler
// that's mocked in the test environment takes precedence over a dynamic handler.
func TestNexusDynamicWorkflowTestEnvironmentMock(t *testing.T) {
	service := nexus.NewService("tools")

	// Registers a dynamic handler that always throws.
	require.NoError(t, service.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
		temporalnexus.DynamicTemporalOperationOptions{
			Start: func(context.Context, temporalnexus.NexusClient, converter.RawValue, temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
				return temporalnexus.TemporalOperationResult[any]{}, nexus.NewHandlerErrorf(nexus.HandlerErrorTypeInternal, "dynamic handler must not run for a mocked name")
			},
		},
	)))
	caller := func(ctx workflow.Context) (string, error) {
		var value string
		err := workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, "echo", "input", workflow.NexusOperationOptions{}).Get(ctx, &value)
		return value, err
	}
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterNexusService(service)
	require.PanicsWithValue(t,
		`operation "echo" expects input type *nexus.LazyValue, got string`,
		func() { env.OnNexusOperation(service, "echo", "input", mock.Anything) },
	)

	// Add a mock handler for an 'echo' operation for 'input' input. We want to ensure this is not shadowed
	// by an actual dynamic handler registered on the service.
	env.OnNexusOperation(service, nexus.NewOperationReference[string, string]("echo"), "input", mock.Anything).
		Return(&nexus.HandlerStartOperationResultSync[string]{Value: "mocked"}, nil)
	env.ExecuteWorkflow(caller)
	require.NoError(t, env.GetWorkflowError())
	var result string
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, "mocked", result)
}

// TestNexusDynamicWorkflowTestEnvironmentMixedMocks checks that a Nexus service with all 3 of:
// - registered named Nexus operation handler
// - mocked Nexus operation handler in the test environment
// - dynamic handler
// works as expected in test. Operations that have named handlers (mocked or registered) should
// execute via those handlers. Other operations get picked up by the dynamic handler.
func TestNexusDynamicWorkflowTestEnvironmentMixedMocks(t *testing.T) {
	service := nexus.NewService("tools")
	require.NoError(t, service.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
		temporalnexus.DynamicTemporalOperationOptions{
			Start: func(ctx context.Context, _ temporalnexus.NexusClient, input converter.RawValue, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
				var value string
				if err := converter.GetDefaultDataConverter().FromPayload(input.Payload(), &value); err != nil {
					return temporalnexus.TemporalOperationResult[any]{}, err
				}
				return temporalnexus.NewSyncResult[any](nexus.ExtractHandlerInfo(ctx).Operation + ":" + value), nil
			},
		},
	)))
	service.MustRegister(nexus.NewSyncOperation("named", func(_ context.Context, input string, _ nexus.StartOperationOptions) (string, error) {
		return "named:" + input, nil
	}))
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterNexusService(service)
	env.OnNexusOperation(service, nexus.NewOperationReference[string, string]("mocked"), "input", mock.Anything).
		Return(&nexus.HandlerStartOperationResultSync[string]{Value: "mocked:input"}, nil).Once()
	var started []string
	env.SetOnNexusOperationStartedListener(func(service, operation string, input converter.EncodedValue) {
		require.Equal(t, "tools", service)
		var value string
		require.NoError(t, input.Get(&value))
		require.Equal(t, "input", value)
		started = append(started, operation)
	})
	env.ExecuteWorkflow(func(ctx workflow.Context) ([]string, error) {
		var results []string
		for _, operation := range []string{"mocked", "named", "unmatched"} {
			var result string
			if err := workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, operation, "input", workflow.NexusOperationOptions{}).Get(ctx, &result); err != nil {
				return nil, err
			}
			results = append(results, result)
		}
		return results, nil
	})
	require.NoError(t, env.GetWorkflowError())
	var results []string
	require.NoError(t, env.GetWorkflowResult(&results))
	require.Equal(t, []string{"mocked:input", "named:input", "unmatched:input"}, results)
	require.Equal(t, []string{"mocked", "named", "unmatched"}, started)
	env.AssertExpectations(t)
}

func waitForCancel(ctx workflow.Context, _ string) (string, error) {
	return "", workflow.Await(ctx, func() bool { return false })
}

// TestNexusDynamicWorkflowTestEnvironmentCancel checks that the test environment cancels the Workflow started by the fallback.
func TestNexusDynamicWorkflowTestEnvironmentCancel(t *testing.T) {
	service := nexus.NewService("tools")
	require.NoError(t, service.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
		temporalnexus.DynamicTemporalOperationOptions{
			Start: func(ctx context.Context, nc temporalnexus.NexusClient, input converter.RawValue, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
				var id string
				if err := converter.GetDefaultDataConverter().FromPayload(input.Payload(), &id); err != nil {
					return temporalnexus.TemporalOperationResult[any]{}, err
				}
				return temporalnexus.StartUntypedWorkflow[any](ctx, nc, client.StartWorkflowOptions{ID: id}, waitForCancel, id)
			},
		},
	)))
	caller := func(ctx workflow.Context) error {
		ctx, cancel := workflow.WithCancel(ctx)
		fut := workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, "wait", "backing-id", workflow.NexusOperationOptions{})
		var exec workflow.NexusOperationExecution
		if err := fut.GetNexusOperationExecution().Get(ctx, &exec); err != nil {
			return err
		}
		cancel()
		return fut.Get(ctx, nil)
	}
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(waitForCancel)
	env.RegisterNexusService(service)
	env.ExecuteWorkflow(caller)
	require.True(t, env.IsWorkflowCompleted())
	var canceledErr *temporal.CanceledError
	require.ErrorAs(t, env.GetWorkflowError(), &canceledErr)
}

// TestNexusDynamicWorkflowTestEnvironmentError checks that fallback errors reach the caller without becoming missing-operation panics.
func TestNexusDynamicWorkflowTestEnvironmentError(t *testing.T) {
	for _, errorType := range []nexus.HandlerErrorType{nexus.HandlerErrorTypeNotFound, nexus.HandlerErrorTypeBadRequest} {
		t.Run(string(errorType), func(t *testing.T) {
			service := nexus.NewService("tools")
			require.NoError(t, service.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
				temporalnexus.DynamicTemporalOperationOptions{
					Start: func(context.Context, temporalnexus.NexusClient, converter.RawValue, temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
						return temporalnexus.TemporalOperationResult[any]{}, nexus.NewHandlerErrorf(errorType, "rejected by fallback")
					},
				},
			)))
			caller := func(ctx workflow.Context) error {
				return workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, "reject", "input", workflow.NexusOperationOptions{}).Get(ctx, nil)
			}
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterNexusService(service)
			env.ExecuteWorkflow(caller)
			require.True(t, env.IsWorkflowCompleted())
			var handlerErr *nexus.HandlerError
			require.ErrorAs(t, env.GetWorkflowError(), &handlerErr)
			require.Equal(t, errorType, handlerErr.Type)
			require.Equal(t, "rejected by fallback", handlerErr.Message)
		})
	}
}

// TestNexusDynamicServiceWorkflowTestEnvironment checks routing between a named service and a dynamic service in the
// test environment. A mock applies only to its service and operation names. Other requests still reach the dynamic
// service.
func TestNexusDynamicServiceWorkflowTestEnvironment(t *testing.T) {
	for _, tc := range []struct{ service, operation, want string }{
		{"tools", "named", "static"},
		{"orders", "describe", "orders:input"},
		{"orders", "create", "orders/create:input"},
		{"orders", "mocked", "mock result"},
		{"billing", "mocked", "billing/mocked:input"},
	} {
		t.Run(tc.service+"/"+tc.operation, func(t *testing.T) {
			tools := nexus.NewService("tools")
			tools.MustRegister(nexus.NewSyncOperation("named", func(context.Context, string, nexus.StartOperationOptions) (string, error) {
				return "static", nil
			}))
			dynamic := nexus.NewDynamicService()
			dynamic.MustRegister(nexus.NewSyncOperation("describe", func(ctx context.Context, value string, _ nexus.StartOperationOptions) (string, error) {
				return nexus.ExtractHandlerInfo(ctx).Service + ":" + value, nil
			}))
			require.NoError(t, dynamic.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
				temporalnexus.DynamicTemporalOperationOptions{
					Start: func(ctx context.Context, _ temporalnexus.NexusClient, input converter.RawValue, _ temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
						var value string
						if err := converter.GetDefaultDataConverter().FromPayload(input.Payload(), &value); err != nil {
							return temporalnexus.TemporalOperationResult[any]{}, err
						}
						info := nexus.ExtractHandlerInfo(ctx)
						return temporalnexus.NewSyncResult[any](info.Service + "/" + info.Operation + ":" + value), nil
					},
				},
			)))
			caller := func(ctx workflow.Context) (string, error) {
				var value string
				err := workflow.NewNexusClient("endpoint", tc.service).ExecuteOperation(ctx, tc.operation, "input", workflow.NexusOperationOptions{}).Get(ctx, &value)
				return value, err
			}
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterNexusService(tools)
			env.RegisterNexusService(dynamic)
			env.OnNexusOperation("orders", nexus.NewOperationReference[string, string]("mocked"), "input", mock.Anything).
				Return(&nexus.HandlerStartOperationResultSync[string]{Value: "mock result"}, nil)
			env.ExecuteWorkflow(caller)
			require.NoError(t, env.GetWorkflowError())
			var result string
			require.NoError(t, env.GetWorkflowResult(&result))
			require.Equal(t, tc.want, result)
		})
	}
}

// TestNexusDynamicServiceMockScope checks that a mock for one service name does not add its operation to a dynamic
// service that has no dynamic operation.
func TestNexusDynamicServiceMockScope(t *testing.T) {
	for _, tc := range []struct{ service, operation, want, wantErr string }{
		{service: "orders", operation: "mocked", want: "mock result"},
		{service: "orders", operation: "describe", want: "describe mock"},
		{service: "billing", operation: "describe", want: "billing:input"},
		{service: "billing", operation: "mocked", wantErr: "handler error"},
	} {
		t.Run(tc.service+"/"+tc.operation, func(t *testing.T) {
			dynamic := nexus.NewDynamicService()
			dynamic.MustRegister(nexus.NewSyncOperation("describe", func(ctx context.Context, value string, _ nexus.StartOperationOptions) (string, error) {
				return nexus.ExtractHandlerInfo(ctx).Service + ":" + value, nil
			}))
			suite := testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterNexusService(dynamic)
			env.OnNexusOperation("orders", nexus.NewOperationReference[string, string]("mocked"), "input", mock.Anything).
				Return(&nexus.HandlerStartOperationResultSync[string]{Value: "mock result"}, nil)
			// A second mock of the same operation can use the operation name.
			env.OnNexusOperation("orders", "mocked", "other input", mock.Anything).
				Return(&nexus.HandlerStartOperationResultSync[string]{Value: "other result"}, nil)
			env.OnNexusOperation("orders", "describe", "input", mock.Anything).
				Return(&nexus.HandlerStartOperationResultSync[string]{Value: "describe mock"}, nil)
			require.Nil(t, dynamic.Operation("mocked"))
			env.ExecuteWorkflow(func(ctx workflow.Context) (string, error) {
				var value string
				err := workflow.NewNexusClient("endpoint", tc.service).ExecuteOperation(ctx, tc.operation, "input", workflow.NexusOperationOptions{}).Get(ctx, &value)
				return value, err
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, env.GetWorkflowError(), tc.wantErr)
				return
			}
			require.NoError(t, env.GetWorkflowError())
			var result string
			require.NoError(t, env.GetWorkflowResult(&result))
			require.Equal(t, tc.want, result)
		})
	}
}

// TestNexusMockByNameUsesRegisteredOperation checks that a mock by operation name gets its types from the operation
// registered on a named service, not from an earlier mock that used other types.
func TestNexusMockByNameUsesRegisteredOperation(t *testing.T) {
	service := nexus.NewService("tools")
	service.MustRegister(nexus.NewSyncOperation("echo", func(_ context.Context, value string, _ nexus.StartOperationOptions) (string, error) {
		return value, nil
	}))
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterNexusService(service)
	env.OnNexusOperation("tools", nexus.NewOperationReference[string, any]("echo"), "default", mock.Anything).
		Return(&nexus.HandlerStartOperationResultSync[any]{Value: "default result"}, nil).Maybe()
	env.OnNexusOperation("tools", "echo", "input", mock.Anything).
		Return(&nexus.HandlerStartOperationResultSync[string]{Value: "typed result"}, nil)
	env.ExecuteWorkflow(func(ctx workflow.Context) (string, error) {
		var value string
		err := workflow.NewNexusClient("endpoint", "tools").ExecuteOperation(ctx, "echo", "input", workflow.NexusOperationOptions{}).Get(ctx, &value)
		return value, err
	})
	require.NoError(t, env.GetWorkflowError())
	var result string
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, "typed result", result)
}

// TestNexusDynamicServiceRegisteredAfterMock checks that a mock does not hide a dynamic service that a plugin
// registers later, when the environment starts.
func TestNexusDynamicServiceRegisteredAfterMock(t *testing.T) {
	plugin, err := temporal.NewSimplePlugin(temporal.SimplePluginOptions{
		Name: "dynamic-service",
		RunContextBefore: func(_ context.Context, options temporal.SimplePluginRunContextBeforeOptions) error {
			dynamic := nexus.NewDynamicService()
			dynamic.MustRegister(nexus.NewSyncOperation("describe", func(ctx context.Context, value string, _ nexus.StartOperationOptions) (string, error) {
				return nexus.ExtractHandlerInfo(ctx).Service + ":" + value, nil
			}))
			options.Registry.RegisterNexusService(dynamic)
			return nil
		},
	})
	require.NoError(t, err)
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{Plugins: []worker.Plugin{plugin}})
	env.OnNexusOperation("orders", nexus.NewOperationReference[string, string]("mocked"), "input", mock.Anything).
		Return(&nexus.HandlerStartOperationResultSync[string]{Value: "mock result"}, nil)
	env.ExecuteWorkflow(func(ctx workflow.Context) ([]string, error) {
		var results []string
		for _, operation := range []string{"mocked", "describe"} {
			var result string
			if err := workflow.NewNexusClient("endpoint", "orders").ExecuteOperation(ctx, operation, "input", workflow.NexusOperationOptions{}).Get(ctx, &result); err != nil {
				return nil, err
			}
			results = append(results, result)
		}
		return results, nil
	})
	require.NoError(t, env.GetWorkflowError())
	var results []string
	require.NoError(t, env.GetWorkflowResult(&results))
	require.Equal(t, []string{"mock result", "orders:input"}, results)
}

// TestNexusDynamicServiceSystemEndpoint checks that the dynamic service does not receive requests to the system
// endpoint. The server handles these requests.
func TestNexusDynamicServiceSystemEndpoint(t *testing.T) {
	calls := 0
	dynamic := nexus.NewDynamicService()
	require.NoError(t, dynamic.RegisterDynamic(temporalnexus.MustNewDynamicTemporalOperation(
		temporalnexus.DynamicTemporalOperationOptions{
			Start: func(context.Context, temporalnexus.NexusClient, converter.RawValue, temporalnexus.StartTemporalOperationOptions) (temporalnexus.TemporalOperationResult[any], error) {
				calls++
				return temporalnexus.NewSyncResult[any]("unexpected"), nil
			},
		},
	)))
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterNexusService(dynamic)
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		opts := workflow.SignalWithStartWorkflowOptions{TaskQueue: "task-queue"}
		return workflow.SignalWithStartWorkflow(ctx, opts, "id", "signal", nil, "workflow").Get(ctx, nil)
	})
	require.ErrorContains(t, env.GetWorkflowError(), "handler error")
	require.Zero(t, calls)
}

// TestNexusDynamicServiceRegistration checks that only one dynamic service can be registered, and that a service with
// no name is still rejected.
func TestNexusDynamicServiceRegistration(t *testing.T) {
	suite := testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	require.PanicsWithError(t, "tried to register a service with no name", func() {
		env.RegisterNexusService(nexus.NewService(""))
	})
	dynamic := nexus.NewDynamicService()
	env.RegisterNexusService(dynamic)
	require.PanicsWithValue(t, "a dynamic Nexus service is already registered", func() {
		env.RegisterNexusService(nexus.NewDynamicService())
	})
	require.PanicsWithValue(t, "cannot mock a dynamic Nexus service, pass the requested service name as a string", func() {
		env.OnNexusOperation(dynamic, nexus.NewOperationReference[string, string]("create"), "input", mock.Anything)
	})
}
