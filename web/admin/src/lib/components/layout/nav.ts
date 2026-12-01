import { LayoutDashboard, Play, Gauge, Activity, Users, Settings } from '../../icons';
import type { MessageKey } from '../../i18n/index.svelte';
import type { RouteName } from '../../router.svelte';

export const NAV: { path: string; label: MessageKey; icon: typeof LayoutDashboard; match: RouteName[] }[] = [
  { path: '/', label: 'nav.overview', icon: LayoutDashboard, match: ['overview'] },
  { path: '/playback', label: 'nav.playback', icon: Play, match: ['playback'] },
  { path: '/performance', label: 'nav.performance', icon: Gauge, match: ['performance'] },
  { path: '/traffic', label: 'nav.traffic', icon: Activity, match: ['traffic'] },
  { path: '/users', label: 'nav.users', icon: Users, match: ['users', 'user'] },
  { path: '/system', label: 'nav.system', icon: Settings, match: ['system'] },
];
