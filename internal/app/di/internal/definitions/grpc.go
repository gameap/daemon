package definitions

import (
	"context"

	"github.com/gameap/daemon/internal/app/fsutil"
	grpcclient "github.com/gameap/daemon/internal/app/grpc"
	"github.com/gameap/daemon/internal/app/repositories"
	serversscheduler "github.com/gameap/daemon/internal/app/servers_scheduler"
)

func CreateGameStore() *grpcclient.GameStore {
	return grpcclient.NewGameStore()
}

// FileManagerBoundaries returns what confines the requests of the file
// manager, its transfers and its archives: the directory of every game server
// the daemon knows, each a boundary made for the user the game server runs as
// (see fsutil.WithServerTenants), and the directories the node keeps for
// itself, which a symlink in place of the directory of a game server may not
// lead to.
func FileManagerBoundaries(ctx context.Context, c Container) []fsutil.ConfineOption {
	serverRepo := c.Repositories().ServerRepository(ctx).(*repositories.ServerRepository)
	cfg := c.Cfg(ctx)

	return []fsutil.ConfineOption{
		fsutil.WithServerTenants(serverRepo),
		fsutil.WithReservedDirs(cfg.SteamCMDPath, cfg.ToolsPath),
	}
}

func CreateGatewayClient(ctx context.Context, c Container, gameStore *grpcclient.GameStore) *grpcclient.GatewayClient {
	cfg := c.Cfg(ctx)

	taskManager := c.Services().GdTaskManager(ctx)
	serverRepo := c.Repositories().ServerRepository(ctx).(*repositories.ServerRepository)

	taskHandler := grpcclient.NewGRPCTaskHandler(
		taskManager,
		serverRepo,
	)

	commandHandler := grpcclient.NewGRPCCommandHandler(
		c.Services().ExtendableExecutor(ctx),
		cfg.WorkPath,
	)

	fileHandler := grpcclient.NewGRPCFileHandler(cfg.WorkPath, FileManagerBoundaries(ctx, c)...)

	serverHandler := grpcclient.NewGRPCServerHandler(
		serverRepo,
		gameStore,
	)

	heartbeatCollector := grpcclient.NewHeartbeatCollector(cfg.WorkPath)

	client := grpcclient.NewGatewayClient(
		cfg,
		taskHandler,
		commandHandler,
		fileHandler,
		serverHandler,
		heartbeatCollector,
		nil,
		taskHandler,
		gameStore,
		taskManager,
		serverRepo,
	)

	return client
}

func CreateConnectionManager(
	ctx context.Context,
	c Container,
	gameStore *grpcclient.GameStore,
	client *grpcclient.GatewayClient,
) *grpcclient.ConnectionManager {
	cfg := c.Cfg(ctx)
	fileTransferClient := CreateFileTransferClient(ctx, c)
	serverRepo := c.Repositories().ServerRepository(ctx).(*repositories.ServerRepository)

	transferHandler := grpcclient.NewGRPCTransferHandler(
		cfg.WorkPath,
		fileTransferClient,
		client,
		4,
		FileManagerBoundaries(ctx, c)...,
	)
	client.SetTransferHandler(transferHandler)

	// 0 selects the handler's own default concurrency.
	archiveHandler := grpcclient.NewGRPCArchiveHandler(cfg.WorkPath, client, 0, FileManagerBoundaries(ctx, c)...)
	client.SetArchiveHandler(archiveHandler)

	attachHandler := grpcclient.NewGRPCAttachHandler(
		serverRepo,
		c.Services().ProcessManager(ctx),
		client,
	)
	client.SetAttachHandler(attachHandler)
	go attachHandler.RunIdleChecker(ctx)

	consoleLogHandler := grpcclient.NewGRPCConsoleLogHandler(
		serverRepo,
		c.Services().ProcessManager(ctx),
	)
	client.SetConsoleLogHandler(consoleLogHandler)

	httpProxyHandler := grpcclient.NewGRPCHTTPProxyHandler()
	client.SetHTTPProxyHandler(httpProxyHandler)

	if cfg.Metrics.IsEnabled() {
		AttachMetricsHandler(client, c.MetricsService(ctx))
	}

	c.Services().GdTaskManager(ctx).SetTaskStatusSender(client)

	scheduler := serversscheduler.NewScheduler(
		cfg,
		c.ServerCommandFactory(ctx),
		serverRepo,
		client,
	)
	client.SetServerTaskFlow(scheduler)
	c.SetServersScheduler(scheduler)
	c.ProcessRunner(ctx).SetServersScheduler(scheduler)

	cm := grpcclient.NewConnectionManager(cfg, client)
	cm.OnConnect(fileTransferClient.SetConnection)

	return cm
}

func CreateFileTransferClient(ctx context.Context, c Container) *grpcclient.FileTransferClient {
	cfg := c.Cfg(ctx)
	return grpcclient.NewFileTransferClient(cfg)
}

func CreateServerStatusReporter(
	_ context.Context, _ Container, client *grpcclient.GatewayClient,
) *grpcclient.ServerStatusReporter {
	return grpcclient.NewServerStatusReporter(client)
}
