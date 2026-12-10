import { mount } from 'svelte'
import App from './App.svelte'
import './style.css'
import './features.css'
import './cover.css'

const target = document.getElementById('app')
if (!target) throw new Error('Missing Studio application root')
mount(App, { target })
