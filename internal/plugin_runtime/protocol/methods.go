package protocol

// RPC 方法名常量，对齐 Host rpc_server / supervisor 注册表（子集）
const (
	MethodRunnerHello           = "runner.hello"
	MethodRunnerReady           = "runner.ready"
	MethodRunnerStartupProgress = "runner.startup_progress"
	MethodRunnerLogBatch        = "runner.log_batch"

	MethodHostPing = "host.ping"
	MethodPing     = "ping"

	MethodCapCall = "cap.call"

	MethodHostRouteMessage              = "host.route_message"
	MethodHostUpdateMessageGatewayState = "host.update_message_gateway_state"

	MethodPluginDescribe             = "plugin.describe"
	MethodPluginActivate             = "plugin.activate"
	MethodPluginDeactivate           = "plugin.deactivate"
	MethodPluginBootstrap            = "plugin.bootstrap"
	MethodPluginRegisterComponents   = "plugin.register_components"
	MethodPluginRegisterPlugin       = "plugin.register_plugin"
	MethodPluginUnregister           = "plugin.unregister"
	MethodPluginHealth               = "plugin.health"
	MethodPluginInvokeHook           = "plugin.invoke_hook"
	MethodPluginEmitEvent            = "plugin.emit_event"
	MethodPluginConfigUpdated        = "plugin.config_updated"
	MethodPluginConfigWidgets        = "plugin.config_widgets"
	MethodPluginValidateConfig       = "plugin.validate_config"
	MethodPluginInspectConfig        = "plugin.inspect_config"
	MethodPluginDesktopPetButtons    = "plugin.desktop_pet_buttons"
	MethodPluginPrepareShutdown      = "plugin.prepare_shutdown"
	MethodPluginShutdown             = "plugin.shutdown"
	MethodPluginReload               = "plugin.reload"
	MethodPluginReloadBatch          = "plugin.reload_batch"
	MethodPluginUnloadBatch          = "plugin.unload_batch"
	MethodPluginRecover              = "plugin.recover"
	MethodPluginInvokeTool           = "plugin.invoke_tool"
	MethodPluginInvokeAction         = "plugin.invoke_action"
	MethodPluginInvokeCommand        = "plugin.invoke_command"
	MethodPluginInvokeAPI            = "plugin.invoke_api"
	MethodPluginInvokeReplyExtension = "plugin.invoke_reply_extension"
	MethodPluginInvokeMessageGateway = "plugin.invoke_message_gateway"
	MethodPluginInvokeLLMProvider    = "plugin.invoke_llm_provider"

	MethodWebUIReloadDocuments = "plugin.webui.reload_documents"
	MethodBridgeShutdown       = "bridge.shutdown"

	MethodCapPrefix = "cap."
)
