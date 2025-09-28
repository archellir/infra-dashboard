import type { FunctionalComponent } from "preact";
import { stackItems } from "@data/stackItems";
import { StackListItem } from "@components/stackList/StackItem";

export const StackList: FunctionalComponent = () => {
  return (
    <ul
      role="list"
      class="grid grid-cols-2 sm:grid-cols-2 lg:grid-cols-3 gap-8 sm:gap-12"
    >
      {stackItems.map(({ name, icon, url }) => (
        <StackListItem name={name} icon={icon} url={url} />
      ))}
    </ul>
  );
};
