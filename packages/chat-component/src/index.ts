// API client
export { createChatAPI } from './ChatAPI';
export type { ChatAPI } from './ChatAPI';
export { ChatAPIProvider, useChatAPI } from './ChatAPIContext';

// Components
export { ChatPanel } from './ChatPanel';
export type { ChatPanelHandle } from './ChatPanel';
export { ChatAppShell } from './ChatAppShell';
export type {
  ChatAppShellProps,
  ChatAppShellDestination,
  ChatAppShellHeaderApi,
  ChatAppShellNavApi,
  ChatAppShellDestinationApi,
} from './ChatAppShell';
export type { MobileRegion } from './MobileRegionSwitch';
export { CanvasPanel } from './CanvasPanel';
export { ModeToggle } from './ModeToggle';
export { CapabilityControls } from './CapabilityControls';
export { BookmarkPrompts } from './BookmarkPrompts';
export type { BookmarkPrompt } from './BookmarkPrompts';
export { ActionConfirmation } from './ActionConfirmation';
export { ToolStatusCard } from './ToolStatusCard';
export {
  ChatRenderExtensionProvider,
  createPanelExtensionRegistry,
} from './PanelExtensions';
export type {
  ChatRenderExtensionProviderProps,
  PanelExtensionContext,
  PanelExtensionDefinition,
  PanelExtensionMetadata,
  PanelExtensionRegistry,
  PanelExtensionRendererProps,
} from './PanelExtensions';

// Hook
export { useChatPanel } from './useChatPanel';
export type { ApprovalDetails, ApprovalReceipt } from './approval';

// Types
export type {
  ChatMessage,
  Capability,
  PendingApproval,
  ChatMode,
  InteractiveSubmissionState,
  CanvasHandoff,
  CanvasHandoffKind,
  CanvasTab,
  CanvasEventInfo,
  CanvasTabSummary,
  CanvasControlOptions,
  HostCanvasTabInput,
} from './useChatPanel';

// Charts
export { ChartBlock, DashboardBlock, ObjectDetailBlock, AutoJsonBlock } from './charts';
export type { PanelData, DashboardData, ChartData, PanelWidth, ObjectDetailData } from './charts';
