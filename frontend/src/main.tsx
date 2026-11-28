import React from 'react'
import ReactDOM from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { BrowserRouter } from 'react-router-dom'
import { App } from './app/App'
import { SnackbarProvider } from './components/Snackbar'
import './app/styles.css'

const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode><QueryClientProvider client={client}><BrowserRouter><SnackbarProvider><App /></SnackbarProvider></BrowserRouter></QueryClientProvider></React.StrictMode>,
)
