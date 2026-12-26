import React from 'react'
import { createRoot } from 'react-dom/client'
import { I18nProvider } from '../src/mdd/i18n.jsx'
import App from '../src/mdd/App.jsx'
import '../src/mdd/index.css'

localStorage.setItem('mdd-language', 'en')

createRoot(document.getElementById('root')).render(
  <I18nProvider>
    <App />
  </I18nProvider>,
)
