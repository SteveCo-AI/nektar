import { mount } from 'svelte'
import { installCSRFHeaderInterceptor } from './lib/api'
import App from './App.svelte'

installCSRFHeaderInterceptor()
mount(App, { target: document.getElementById('app')! })
