import { mount } from 'svelte';
import './app.css';
import App from './App.svelte';
import { applyTheme } from './lib/ui.svelte';
import { initLocale } from './lib/i18n/index.svelte';

applyTheme();
void initLocale();

export default mount(App, { target: document.getElementById('app')! });
