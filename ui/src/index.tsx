import { createRoot } from 'react-dom/client';
import React from 'react';
import App from '@app/index';

const container = document.getElementById('root');
if (container === null) {
  throw new Error('Root element not found');
}
const root = createRoot(container);
root.render(<App />);
