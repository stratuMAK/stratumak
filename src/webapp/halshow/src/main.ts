// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

import { createApp } from 'vue';
import App from './App.vue';
import { halshowStore } from './stores/halshow';

createApp(App).mount('#app');

// Auto-connect on load
halshowStore.connect();
