import dynamic from "next/dynamic";
import { useTab } from "@/app/hooks/use-tab";
import Chats from "./chats";

const Settings = dynamic(() => import("./settings"), { ssr: false });

export default function TabPanelSwitcher() {
  const { selectedTab } = useTab();
  const showChats = selectedTab === "chats" || selectedTab === "archived";

  return (
    <div className="relative h-full w-full">
      <div className={`absolute inset-0 ${showChats ? "visible" : "invisible pointer-events-none"}`}>
        <Chats selectedTab={selectedTab} />
      </div>
      {!showChats && (selectedTab === "settings"
        ? <Settings />
        : <div className="text-white">Coming soon...</div>)}
    </div>
  );
}
