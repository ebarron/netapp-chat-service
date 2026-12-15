import { createRoot } from 'react-dom/client';
import { MantineProvider } from '@mantine/core';
import '@mantine/core/styles.css';
import { ChatPanel, ChatAPIProvider, createChatAPI } from 'approval-component';
import 'approval-component-styles';

localStorage.setItem('chat-component-show-traces', 'true');
const api = createChatAPI(window.location.origin);
createRoot(document.getElementById('root')).render(
  <MantineProvider>
    <ChatAPIProvider value={api}>
      <ChatPanel opened fullPage onClose={() => {}} historyStorageKey="fixture-account" />
    </ChatAPIProvider>
  </MantineProvider>,
);
