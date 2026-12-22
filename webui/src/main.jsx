import React from 'react'
import { createRoot } from 'react-dom/client'
import './mdd/index.css'
import App from './mdd/App.jsx'
import DesktopApp from './mdd/desktop/DesktopApp.jsx'
import { I18nProvider } from './mdd/i18n.jsx'

const isDesktopShell = typeof window !== 'undefined' && window.location.pathname.startsWith('/desktop')

createRoot(document.getElementById('root')).render(
  <I18nProvider>{isDesktopShell ? <DesktopApp /> : <App />}</I18nProvider>,
)
